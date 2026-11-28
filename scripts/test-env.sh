# 在项目根目录 source；Compose 首次初始化数据卷时自动创建专用测试库。
export COMPOSE_PROJECT_NAME='ai-code-reviewer'
export TEST_DATABASE_URL='postgres://review:review_dev_password@127.0.0.1:5438/ai_code_reviewer_test?sslmode=disable'
export TEST_RABBITMQ_URL='amqp://review:review_dev_password@127.0.0.1:5676/'
export TEST_REDIS_URL='redis://127.0.0.1:6382/0'
