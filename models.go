//go:build linux

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

type selection struct{ model, effort string }

func nativeDefault(value string) string {
	if value == "" {
		return "nativo"
	}
	return value
}

func (s selection) args(agent string) []string {
	var args []string
	if s.model != "" {
		args = append(args, "--model", s.model)
	}
	if s.effort != "" {
		if agent == "codex" {
			args = append(args, "-c", "model_reasoning_effort="+s.effort)
		} else {
			args = append(args, "--effort", s.effort)
		}
	}
	return args
}

const commonLevels = "low medium high xhigh max"

func (opts *Options) resolve(name string, first bool) error {
	s := opts.Settings[name]
	prefix := "AGENT_RUN_" + strings.ToUpper(name) + "_"
	if first {
		if opts.Model != "" {
			s.model = opts.Model
		}
		if opts.Effort != "" {
			s.effort = opts.Effort
		}
	}
	if s.model == "" {
		s.model = strings.TrimSpace(os.Getenv(prefix + "MODEL"))
	}
	if s.effort == "" {
		s.effort = strings.TrimSpace(os.Getenv(prefix + "EFFORT"))
	}
	if strings.HasPrefix(s.model, "-") || strings.ContainsAny(s.model, "\r\n\t\x1b") {
		return fmt.Errorf("modelo inválido para %s: %q", name, s.model)
	}
	levels := commonLevels
	switch name {
	case "agy":
		levels += " none"
	case "codex":
		levels += " none minimal ultra persistent"
	}
	if s.effort != "" && !slices.Contains(strings.Fields(levels), s.effort) {
		return fmt.Errorf("esforço inválido para %s: %q (opções da CLI: %s)", name, s.effort, levels)
	}
	opts.Settings[name] = s
	return nil
}

func codexModels(data []byte) (string, error) {
	var catalog struct {
		Models []struct {
			Slug, Visibility string
			Levels           []struct{ Effort string } `json:"supported_reasoning_levels"`
		}
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		return "", err
	}
	var lines strings.Builder
	for _, m := range catalog.Models {
		if m.Visibility != "list" {
			continue
		}
		var levels []string
		for _, l := range m.Levels {
			levels = append(levels, l.Effort)
		}
		fmt.Fprintf(&lines, "%-26s %s\n", m.Slug, strings.Join(levels, ", "))
	}
	if lines.Len() == 0 {
		return "", fmt.Errorf("catálogo vazio")
	}
	return lines.String(), nil
}

func listModels(order []string) error {
	var failed []string
	for _, name := range order {
		fmt.Printf("\n%s\n", strings.ToUpper(name))
		if _, err := exec.LookPath(name); err != nil {
			fmt.Println("CLI ausente")
			failed = append(failed, name)
			continue
		}
		if name == "claude" {
			fmt.Println("Exemplos de aliases: opus, sonnet, fable. Consulte /model no Claude para ver as opções da conta.")
			fmt.Println("Esforços da CLI (variam por modelo):", commonLevels)
			continue
		}
		args := []string{"models"}
		if name == "codex" {
			args = []string{"debug", "models"}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		cancel()
		result := string(out)
		if name == "codex" && err == nil {
			result, err = codexModels(out)
		}
		if err != nil || strings.TrimSpace(result) == "" {
			fmt.Printf("Catálogo indisponível. Confira com %s %s.\n", name, strings.Join(args, " "))
			failed = append(failed, name)
			continue
		}
		if name == "agy" {
			fmt.Println("Esforços da CLI (variam por modelo): none", commonLevels)
		}
		fmt.Println(strings.TrimSpace(result))
	}
	if len(failed) > 0 {
		return fmt.Errorf("consulta incompleta para %s", strings.Join(failed, ", "))
	}
	return nil
}
