//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"time"
)

type quotaWindow struct {
	UsedPercent *float64
	ResetsAt    int64
}

type codexLimits struct {
	LimitID              string
	Primary, Secondary   *quotaWindow
	RateLimitReachedType *string
	SpendControlReached  bool
}

// Only affirmative, current evidence can override a terminal warning.
func (q codexLimits) available(now time.Time) bool {
	if q.LimitID != "codex" || q.RateLimitReachedType != nil || q.SpendControlReached {
		return false
	}
	for _, w := range []*quotaWindow{q.Primary, q.Secondary} {
		if w == nil || w.UsedPercent == nil || *w.UsedPercent < 0 || *w.UsedPercent >= 100 || w.ResetsAt <= now.Unix() {
			return false
		}
	}
	return true
}

func codexAvailable(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "app-server")
	in, err := cmd.StdinPipe()
	if err != nil {
		return false
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	defer out.Close()
	if cmd.Start() != nil {
		return false
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	decoder := json.NewDecoder(out)
	for i, request := range []string{
		`{"id":1,"method":"initialize","params":{"clientInfo":{"name":"agent-run","version":"1"}}}`,
		`{"method":"initialized"}` + "\n" + `{"id":2,"method":"account/rateLimits/read","params":{}}`,
	} {
		if _, err := fmt.Fprintln(in, request); err != nil {
			return false
		}
		for {
			var reply struct {
				ID     int
				Result *struct{ RateLimits codexLimits }
			}
			if decoder.Decode(&reply) != nil {
				return false
			}
			if reply.ID != i+1 {
				continue
			}
			if reply.Result == nil {
				return false
			}
			if i == 1 {
				return reply.Result.RateLimits.available(time.Now())
			}
			break
		}
	}
	return false
}

func (s *StateStore) loadForSelection(ctx context.Context, order []string) (State, error) {
	state, err := s.Load()
	deadline := state.Cooldowns["codex"]
	if err != nil || !slices.Contains(order, "codex") || !deadline.After(time.Now()) || !codexAvailable(ctx) {
		return state, err
	}
	// Query outside the lock and preserve any concurrent supervisor's update.
	err = s.withLock(func() error {
		current, err := s.readUnlocked()
		if err != nil {
			return err
		}
		state = current
		if !state.Cooldowns["codex"].Equal(deadline) {
			return nil
		}
		delete(state.Cooldowns, "codex")
		return s.writeUnlocked(state)
	})
	return state, err
}
