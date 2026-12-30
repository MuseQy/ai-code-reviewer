package agent_test

import (
	"sync"
	"sync/atomic"
	"testing"

	"ai-code-reviewer/internal/agent"
	"ai-code-reviewer/internal/model"
)

func basePlan() model.Optimization {
	return model.Optimization{
		Estimator:        "char-class-v2",
		ContextWindow:    32768,
		SafetyMargin:     512,
		OutputLimit:      1024,
		MaxTotalPrompt:   100000,
		ChunkCount:       1,
		PlannedEstimated: 500,
	}
}

func TestEscalationToolReservation(t *testing.T) {
	s, err := agent.NewSession(agent.Options{
		Enabled:         true,
		MaxRounds:       4,
		MaxTools:        6,
		EscalationTools: 2,
		MaxTokens:       100000,
	}, agent.Tools{}, basePlan())
	if err != nil {
		t.Fatal(err)
	}
	s.EnableEscalationReserve()

	// 普通层最多只能消耗 6 - 2 = 4 次，不能动用给旗舰预留的 2 次。
	if s.RemainingToolsFor(false) != 4 || s.RemainingToolsFor(true) != 6 {
		t.Fatalf("unexpected initial remaining tools: cheap=%d flagship=%d", s.RemainingToolsFor(false), s.RemainingToolsFor(true))
	}
	for i := 0; i < 4; i++ {
		if !s.ToolsRemainingFor(false) || !s.TakeToolFor(false) {
			t.Fatalf("cheap call %d should succeed", i+1)
		}
	}
	if s.RemainingToolsFor(false) != 0 || s.RemainingToolsFor(true) != 2 {
		t.Fatalf("unexpected remaining tools after cheap cap: cheap=%d flagship=%d", s.RemainingToolsFor(false), s.RemainingToolsFor(true))
	}
	if s.ToolsRemainingFor(false) || s.TakeToolFor(false) {
		t.Fatal("cheap exceeded its non-reserved tool quota")
	}

	// 升级后的旗舰层仍享有保底的 2 次工具额度。
	for i := 0; i < 2; i++ {
		if !s.ToolsRemainingFor(true) || !s.TakeToolFor(true) {
			t.Fatalf("flagship call %d should succeed", i+1)
		}
	}
	if s.RemainingToolsFor(false) != 0 || s.RemainingToolsFor(true) != 0 {
		t.Fatalf("expected zero remaining tools: cheap=%d flagship=%d", s.RemainingToolsFor(false), s.RemainingToolsFor(true))
	}
	if s.ToolsRemainingFor(true) || s.TakeToolFor(true) {
		t.Fatal("flagship exceeded global MaxTools")
	}

	m := s.Metrics()
	if m.ToolCalls != 6 || m.MaxTools != 6 || m.EscalationTools != 2 {
		t.Fatalf("unexpected metrics: %+v", m)
	}
}

func TestEscalationToolReservationConcurrentChunks(t *testing.T) {
	s, err := agent.NewSession(agent.Options{
		Enabled:         true,
		MaxRounds:       4,
		MaxTools:        10,
		EscalationTools: 4,
		MaxTokens:       100000,
	}, agent.Tools{}, basePlan())
	if err != nil {
		t.Fatal(err)
	}
	s.EnableEscalationReserve()

	// 模拟多个普通分块先高并发抢工具，随后升级旗舰并发消费，验证绝不超总上限且旗舰至少拿到 4 次。
	var cheapGot, flagshipGot atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if s.TakeToolFor(false) {
					cheapGot.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if cheapGot.Load() != 6 {
		t.Fatalf("expected cheap capped at 6 before flagship runs, got %d", cheapGot.Load())
	}

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if s.TakeToolFor(true) {
					flagshipGot.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if flagshipGot.Load() != 4 {
		t.Fatalf("expected flagship to receive guaranteed 4 tools, got %d", flagshipGot.Load())
	}
	if m := s.Metrics(); m.ToolCalls != 10 {
		t.Fatalf("expected total tool calls 10, got %+v", m)
	}
}

func TestEscalationToolReservationWorkConservingAfterFlagshipUsesReserve(t *testing.T) {
	// 并发分块场景：分块 1 普通用 2 次后升级并用掉旗舰预留的 3 次（共 5 次）；
	// 剩余的 5 次仍应可被仍在跑的普通分块 2 使用，不浪费总额度。
	s, err := agent.NewSession(agent.Options{
		Enabled:         true,
		MaxRounds:       4,
		MaxTools:        10,
		EscalationTools: 3,
		MaxTokens:       100000,
	}, agent.Tools{}, basePlan())
	if err != nil {
		t.Fatal(err)
	}
	s.EnableEscalationReserve()
	for i := 0; i < 2; i++ {
		if !s.TakeToolFor(false) {
			t.Fatal("cheap chunk 1 failed")
		}
	}
	for i := 0; i < 3; i++ {
		if !s.TakeToolFor(true) {
			t.Fatal("flagship chunk 1 failed")
		}
	}
	for i := 0; i < 5; i++ {
		if !s.TakeToolFor(false) {
			t.Fatalf("remaining cheap call %d should succeed after flagship used its reserve", i+1)
		}
	}
	if s.TakeToolFor(false) || s.TakeToolFor(true) {
		t.Fatal("exceeded MaxTools")
	}
}
