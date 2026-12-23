package llm

import (
	"context"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"

	"github.com/fl0w1nd/seekmux/internal/config"
	"github.com/fl0w1nd/seekmux/internal/core"
)

func TestUsageCountsCachedInput(t *testing.T) {
	got := Usage(fantasy.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 700, CacheCreationTokens: 200})
	want := core.Usage{InputTokens: 1000, OutputTokens: 20, CacheReadTokens: 700, CacheWriteTokens: 200}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestOutputLimitIsTheTighterOne(t *testing.T) {
	limit := func(model, caller int64) int64 {
		m := &Model{}
		if model > 0 {
			m.MaxOutputTokens = &model
		}
		if got := m.outputLimit(caller); got != nil {
			return *got
		}
		return 0
	}
	for _, c := range []struct{ model, caller, want int64 }{
		{0, 0, 0}, {8000, 0, 8000}, {0, 2000, 2000}, {8000, 2000, 2000}, {1000, 2000, 1000},
	} {
		if got := limit(c.model, c.caller); got != c.want {
			t.Errorf("model %d, caller %d: got %d, want %d", c.model, c.caller, got, c.want)
		}
	}
}

type slowFirst struct {
	fantasy.LanguageModel
	sent chan time.Time
}

func (m slowFirst) Generate(context.Context, fantasy.Call) (*fantasy.Response, error) {
	m.sent <- time.Now()
	if len(m.sent) == 1 {
		time.Sleep(250 * time.Millisecond)
	}
	return &fantasy.Response{}, nil
}

func TestLimitedKeepsTheRateLimitForCallsThatQueued(t *testing.T) {
	limit := config.RateLimit{Requests: 1, Window: 50 * time.Millisecond}
	sent := make(chan time.Time, 3)
	m := (&Model{Language: slowFirst{sent: sent}, Key: "m", RateLimit: limit, Concurrency: 1}).Limited(core.NewLimits())
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if _, err := m.Language.Generate(context.Background(), fantasy.Call{}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	<-sent
	second, third := <-sent, <-sent
	if gap := third.Sub(second); gap < limit.Window-5*time.Millisecond {
		t.Fatalf("two calls sent %v apart under a limit of one per %v", gap, limit.Window)
	}
}
