package main

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildCommandYolo(t *testing.T) {
	for _, agent := range []string{"claude", "codex", "agy"} {
		for _, prompt := range []string{"", "teste com espaços"} {
			cmd, err := buildCommand(agent, prompt, selection{})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"ai-memory", "run", "--yolo", "--no-exit-prompt", agent}
			if prompt != "" {
				if agent == "agy" {
					want = append(want, "--prompt-interactive")
				}
				want = append(want, prompt)
			}
			if !slices.Equal(cmd.Args, want) {
				t.Errorf("got %q, want %q", cmd.Args, want)
			}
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
		if !slices.Equal(cmd.Args[5:], expected[name]) {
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
