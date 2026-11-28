// Package queue 封装 RabbitMQ 协议。业务层只关心任务 ID，不需要了解 AMQP 帧。
package queue

import (
	"context" // 发布确认与消费的取消信号。
	"fmt"     // 固定错误文案，不输出带账号密码的 AMQP URL。
	"net"     // 连接与写入也要有限超时，不能只给等待确认设超时。
	"time"    // 心跳、拨号和 socket 写入预算。

	amqp "github.com/rabbitmq/amqp091-go" // RabbitMQ 团队维护的 AMQP 0-9-1 Go 客户端。
)

// Names 用前缀隔离队列；集成测试会使用独立前缀，绝不清理演示队列。
type Names struct{ Exchange, Work, DeadExchange, Dead string }

func Topology(prefix string) Names {
	return Names{Exchange: prefix + ".exchange", Work: prefix + ".tasks", DeadExchange: prefix + ".dead.exchange", Dead: prefix + ".dead"}
}

// Client 一次只供一个发布循环或消费循环使用；不跨 goroutine 并发发布。
type Client struct {
	conn     *amqp.Connection // 长连接通过 AMQP 心跳检测故障。
	channel  *amqp.Channel    // channel 是连接上的逻辑会话，关闭后必须重新建立。
	returned chan amqp.Return // mandatory 消息无匹配队列时由 broker 退回。
	names    Names            // 当前连接使用的拓扑名。
}

// boundedConn 为每次网络 Write 设置上限；库的 PublishWithContext 本身不能中断底层写入。
type boundedConn struct{ net.Conn }

func (c *boundedConn) Write(data []byte) (int, error) {
	if err := c.Conn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return 0, err
	}
	return c.Conn.Write(data) // 所有 AMQP 写入串行通过连接内部的锁，不与下一次写交错。
}

func Connect(rawURL, prefix string) (*Client, error) {
	conn, err := amqp.DialConfig(rawURL, amqp.Config{
		Heartbeat: 10 * time.Second, // broker 或网络断开后，循环重建连接、拓扑和消费者。
		Dial: func(network, addr string) (net.Conn, error) {
			conn, err := net.DialTimeout(network, addr, 3*time.Second)
			if err != nil {
				return nil, err
			}
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				conn.Close()
				return nil, err
			}
			return &boundedConn{Conn: conn}, nil // AMQP 客户端在握手成功后清除握手 deadline。
		},
	})
	if err != nil {
		return nil, fmt.Errorf("RabbitMQ connection unavailable")
	}
	ch, err := conn.Channel()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("RabbitMQ channel unavailable")
	}
	c := &Client{conn: conn, channel: ch, names: Topology(prefix)}
	if err := c.declare(); err != nil {
		c.Close()
		return nil, err
	}
	if err := ch.Confirm(false); err != nil {
		c.Close()
		return nil, fmt.Errorf("cannot enable publisher confirms")
	}
	c.returned = ch.NotifyReturn(make(chan amqp.Return, 1)) // 一次最多一个在途发布，容量 1 足够。
	return c, nil
}

// declare 可重复执行；相同名称但不同属性会明确报错，不能偷偷改已有队列。
func (c *Client) declare() error {
	for _, name := range []string{c.names.Exchange, c.names.DeadExchange} {
		if err := c.channel.ExchangeDeclare(name, "direct", true, false, false, false, nil); err != nil {
			return fmt.Errorf("declare RabbitMQ exchange failed")
		}
	}
	deadArgs := amqp.Table{"x-queue-type": "quorum", "x-delivery-limit": int32(-1)}
	if _, err := c.channel.QueueDeclare(c.names.Dead, true, false, false, false, deadArgs); err != nil {
		return fmt.Errorf("declare dead-letter queue failed")
	}
	if err := c.channel.QueueBind(c.names.Dead, "dead", c.names.DeadExchange, false, nil); err != nil {
		return fmt.Errorf("bind dead-letter queue failed")
	}
	workArgs := amqp.Table{
		"x-queue-type":              "quorum",  // 单节点 Demo 仍只有一份服务实例，不能称为高可用集群。
		"x-delivery-limit":          int32(-1), // 基础设施重连不消耗业务重试次数；业务次数由 PostgreSQL 管。
		"x-dead-letter-exchange":    c.names.DeadExchange,
		"x-dead-letter-routing-key": "dead",
		"x-dead-letter-strategy":    "at-least-once",  // 格式错误的消息也需可靠转交 DLQ。
		"x-overflow":                "reject-publish", // 启用 at-least-once dead-lettering 的必要条件。
	}
	if _, err := c.channel.QueueDeclare(c.names.Work, true, false, false, false, workArgs); err != nil {
		return fmt.Errorf("declare work queue failed; check existing queue properties")
	}
	if err := c.channel.QueueBind(c.names.Work, "review", c.names.Exchange, false, nil); err != nil {
		return fmt.Errorf("bind work queue failed")
	}
	return nil
}

// Publish 返回 nil 必须同时满足：路由成功、收到正向 confirm。
// 若返回错误，调用方必须关闭本 Client 再重连，不能让迟到的确认影响下一次发布。
func (c *Client) Publish(ctx context.Context, kind, messageID string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	exchange := c.names.Exchange
	if kind == "dead" {
		exchange = c.names.DeadExchange
	}
	if kind != "review" && kind != "dead" {
		return fmt.Errorf("unknown outbox kind")
	}
	confirmation, err := c.channel.PublishWithDeferredConfirmWithContext(ctx, exchange, kind, true, false, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent,
		MessageId: messageID, Type: kind, Body: body, Timestamp: time.Now().UTC(),
	}) // mandatory=true：无路由会 basic.return，不能仅凭 confirm 当作进入队列。
	if err != nil || confirmation == nil {
		return fmt.Errorf("RabbitMQ publish failed")
	}
	acknowledged, err := confirmation.WaitContext(ctx)
	if err != nil || !acknowledged {
		return fmt.Errorf("RabbitMQ publish not confirmed")
	}
	select {
	case <-c.returned: // AMQP 保证 mandatory return 在对应 confirm 前发送；库先投递 Return 通知。
		return fmt.Errorf("RabbitMQ message was returned as unroutable")
	default:
		return nil
	}
}

func (c *Client) Consume(ctx context.Context) (<-chan amqp.Delivery, error) {
	return c.ConsumeWithPrefetch(ctx, 1, "")
}

// ConsumeWithPrefetch 按指定并发度设置 QoS prefetch 并开始消费。
// 配合 consumerTag 可在优雅停机时主动调用 Cancel 停止拉取新消息，让在途任务平滑收尾。
func (c *Client) ConsumeWithPrefetch(ctx context.Context, prefetch int, consumerTag string) (<-chan amqp.Delivery, error) {
	if prefetch < 1 {
		prefetch = 1
	}
	if err := c.channel.Qos(prefetch, 0, false); err != nil {
		return nil, fmt.Errorf("set prefetch failed")
	}
	return c.channel.ConsumeWithContext(ctx, c.names.Work, consumerTag, false, false, false, false, nil)
}

// Cancel 通知 broker 停止向该 consumerTag 推送新消息（优雅停机排空阶段使用）。
func (c *Client) Cancel(consumerTag string) error {
	if consumerTag == "" {
		return nil
	}
	return c.channel.Cancel(consumerTag, false)
}

func (c *Client) Close() {
	_ = c.conn.Close() // 关闭连接也关闭 channel；未 Ack 的 delivery 会被 broker 重新投递。
}
