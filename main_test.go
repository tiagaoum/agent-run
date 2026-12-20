package main

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBuildCommandWorkflow(t *testing.T) {
	for _, agent := range agents {
		for _, prompt := range []string{"", "teste com espaços", continuePrompt} {
			cmd, err := buildCommand(agent, prompt, selection{})
			if err != nil {
				t.Fatal(err)
			}
			prefix := []string{"ai-memory", "run", "--yolo", "--no-exit-prompt", agent}
			if !slices.Equal(cmd.Args[:5], prefix) {
				t.Fatal(cmd.Args)
			}
			args := cmd.Args[5:]
			switch {
			case prompt == "" && agent == "codex":
				if len(args) != 2 || args[0] != "-c" || args[1] != "developer_instructions="+strconv.Quote(workflow) {
					t.Fatal(args)
				}
			case prompt == "" && agent == "claude":
				if !slices.Equal(args, []string{"--append-system-prompt", workflow}) {
					t.Fatal(args)
				}
			default:
				if agent == "agy" {
					if args[0] != "--prompt-interactive" {
						t.Fatal(args)
					}
					args = args[1:]
				}
				if prompt == "" {
					prompt = "Aguarde o próximo pedido do usuário sem executar nenhuma ação agora."
				}
				if len(args) != 1 || !strings.HasPrefix(args[0], workflow) || !strings.HasSuffix(args[0], prompt) {
					t.Fatal(args)
				}
			}
		}
	}
	for _, term := range []string{"Conventional Commits", "pull request", "GitHub"} {
		if !strings.Contains(workflow, term) {
			t.Errorf("instrução ausente: %s", term)
		}
	}
}

func TestCheckLogin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		agent, output string
		code          string
		want          loginState
	}{
		{"claude", `{"loggedIn":true}`, "0", signedIn},
		{"claude", `{"loggedIn":false}`, "1", signedOut},
		{"claude", "{}", "0", unknownLogin},
		{"codex", "Not logged in", "1", signedOut},
		{"codex", "Logged in using ChatGPT", "0", signedIn},
		{"agy", "Error: not signed in", "1", signedOut},
		{"agy", "error", "1", unknownLogin},
		{"agy", "signed in", "0", signedIn},
	} {
		path := filepath.Join(dir, tc.agent)
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho '"+tc.output+"'\nexit "+tc.code+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if got := checkLogin(t.Context(), tc.agent); got != tc.want {
			t.Errorf("%s %s: got %s want %s", tc.agent, tc.output, got, tc.want)
		}
	}
}

func TestPriority(t *testing.T) {
	for _, tc := range []struct {
		env  string
		opts Options
		want []string
	}{
		{"", Options{}, []string{"claude", "codex", "agy"}},
		{"agy, codex", Options{}, []string{"agy", "codex"}},
		{"agy, codex", Options{StartAgent: "codex"}, []string{"codex", "agy"}},
		{"agy", Options{StartAgent: "claude"}, []string{"claude", "agy"}},
		{"agy", Options{PrioritySet: true, Priority: "codex,claude"}, []string{"codex", "claude"}},
		{"", Options{PrioritySet: true, Priority: "agy", StartAgent: "codex"}, nil},
		{"", Options{PrioritySet: true}, nil},
		{"agy,agy", Options{}, nil},
		{"agy,", Options{}, nil},
		{"other", Options{}, nil},
	} {
		t.Setenv("AGENT_RUN_PRIORITY", tc.env)
		got, err := orderedAgents(&tc.opts)
		if (err != nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
			t.Errorf("%+v: got %v, %v", tc, got, err)
		}
	}
}

func TestModelPrecedence(t *testing.T) {
	t.Setenv("AGENT_RUN_PRIORITY", "codex:old:low,claude:opus:max,agy")
	t.Setenv("AGENT_RUN_CLAUDE_MODEL", "sonnet")
	t.Setenv("AGENT_RUN_AGY_MODEL", "gemini-4-neon-high")
	t.Setenv("AGENT_RUN_AGY_EFFORT", "high")
	opts := Options{Model: "gpt-6.3-astra", Effort: "xhigh"}
	order, err := orderedAgents(&opts)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string][]string{
		"codex":  {"--model", "gpt-6.3-astra", "-c", "model_reasoning_effort=xhigh", "hello"},
		"claude": {"--model", "opus", "--effort", "max", "hello"},
		"agy":    {"--model", "gemini-4-neon-high", "--effort", "high", "--prompt-interactive", "hello"},
	}
	for _, name := range order {
		cmd, err := buildCommand(name, "hello", opts.Settings[name])
		if err != nil {
			t.Fatal(err)
		}
		want := expected[name]
		want[len(want)-1] = workflow + "\nPedido atual:\nhello"
		if !slices.Equal(cmd.Args[5:], want) {
			t.Fatal(cmd.Args)
		}
	}
}
func TestInvalidModelSettings(t *testing.T) {
	for _, list := range []string{"claude:opus:none", "agy::invalid", "codex:--fresh", "codex:a:b:c"} {
		if _, err := orderedAgents(&Options{Priority: list, PrioritySet: true}); err == nil {
			t.Fatal(list)
		}
	}
}

func TestHelpCoversOptions(t *testing.T) {
	old, args := flag.CommandLine, os.Args
	defer func() { flag.CommandLine, os.Args = old, args }()
	flag.CommandLine = flag.NewFlagSet("agent-run", flag.ContinueOnError)
	os.Args = []string{"agent-run"}
	parseOptions()
	flag.VisitAll(func(f *flag.Flag) {
		if !slices.Contains(strings.Fields(helpText), "--"+f.Name) {
			t.Errorf("opção ausente na ajuda: --%s", f.Name)
		}
	})
}

func TestCodexLimitEvidence(t *testing.T) {
	for _, tc := range []struct {
		output string
		block  bool
	}{
		{"Codex usage limit reached in test output. git reset --soft HEAD", false},
		{"You've hit your usage limit. Your settings reset automatically.", false},
		{"You've hit your usage limit. Try again in 2 hours.", true},
		{"You've hit your usage limit. Try again at 16:30.", true},
	} {
		event, ok := detectLimit("codex", tc.output, defaultCooldown)
		if (ok && event.Confidence == ConfidenceHigh) != tc.block {
			t.Errorf("%q: confidence=%v cooldown=%v", tc.output, event.Confidence, event.Cooldown)
		}
	}
}

func TestCodexCooldownReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		clear          bool
	}{
		{"available", `{"limitId":"codex","primary":{"usedPercent":21,"resetsAt":4102444800},"secondary":{"usedPercent":5,"resetsAt":4102444800}}`, true},
		{"weekly limit", `{"limitId":"codex","primary":{"usedPercent":21,"resetsAt":4102444800},"secondary":{"usedPercent":100,"resetsAt":4102444800}}`, false},
		{"primary limit", `{"limitId":"codex","primary":{"usedPercent":100,"resetsAt":4102444800},"secondary":{"usedPercent":5,"resetsAt":4102444800}}`, false},
		{"missing data", "{}", false},
		{"failed query", "invalid", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_STATE_HOME", dir)
			t.Setenv("PATH", dir)
			mock := `#!/bin/sh
read -r init
echo '{"id":1,"result":{}}'
read -r ready
read -r query
echo '{"id":2,"result":{"rateLimits":` + tc.response + `}}'
`
			if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(mock), 0700); err != nil {
				t.Fatal(err)
			}
			store, err := newStateStore()
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Hour)
			for _, name := range []string{"codex", "agy"} {
				if err := store.SetCooldown(name, deadline); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.loadForSelection(t.Context(), []string{"codex"}); err != nil {
				t.Fatal(err)
			}
			state, err := store.Load()
			if err != nil || state.Cooldowns["codex"].IsZero() != tc.clear || !state.Cooldowns["agy"].Equal(deadline) {
				t.Fatal(state, err)
			}
		})
	}
}
