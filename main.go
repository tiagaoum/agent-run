//go:build linux

package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// ============================================================
// CONSTANTES
// ============================================================

const (
	appName = "agent-run"
	version = "1.0.0-rc2"

	defaultCooldown  = 30 * time.Minute
	resetGracePeriod = 30 * time.Second

	maxBufferSize = 64 * 1024
	maxSwitches   = 6
	maxWait       = 6 * time.Hour

	pollInterval = 100

	interruptTimeout = 5 * time.Second
	terminateTimeout = 3 * time.Second

	confirmationDelay = 1500 * time.Millisecond

	continuePrompt = `Continue a tarefa interrompida por limite de uso do agente anterior.

Antes de alterar qualquer arquivo:

1. Recupere o contexto disponível no ai-memory.
2. Consulte o histórico anterior do workstream, se disponível.
3. Leia as instruções do projeto, incluindo AGENTS.md.
4. Verifique git status, git diff e git diff --cached.
5. Inspecione arquivos não rastreados relevantes.
6. Identifique o objetivo original e os critérios de aceite.
7. Identifique o trabalho já realizado e as etapas pendentes.

Preserve todas as alterações existentes.
Não reinicie a implementação do zero.
Não faça reset, checkout destrutivo ou limpeza de arquivos.
Não repita operações com efeitos externos sem verificar seu estado.
Siga o fluxo Git da sessão para publicar a branch da tarefa. Não execute deploy, pagamentos ou migrations destrutivas sem autorização.

Continue a partir da próxima etapa pendente.

Se não for possível identificar a tarefa original com segurança,
solicite esclarecimentos antes de modificar arquivos.

Ao concluir, execute as validações aplicáveis e apresente o resultado.`
)

var agents = []string{
	"claude",
	"codex",
	"agy",
}

// ============================================================
// CONFIGURAÇÃO
// ============================================================

type Options struct {
	Model, Effort string
	Models        bool
	Settings      map[string]selection
	StartAgent    string
	Priority      string
	PrioritySet   bool
	Order         []string
	Status        bool
	Doctor        bool
	Verbose       bool
	AutoFailover  bool
	AutoContinue  bool
	NoWait        bool
	Version       bool
	MaxSwitches   int
	MaxWait       time.Duration
	Cooldown      time.Duration
	Prompt        string
}

//go:embed help.txt
var helpText string

func parseOptions() Options {
	flag.Usage = func() { fmt.Print(helpText) }
	var opts Options
	flag.StringVar(&opts.Model, "model", "", "Modelo do primeiro agente da prioridade")
	flag.StringVar(&opts.Effort, "effort", "", "Esforço do primeiro agente da prioridade")
	flag.BoolVar(&opts.Models, "models", false, "Listar modelos e esforços")
	flag.Func("priority", "Agentes em ordem, separados por vírgula (ex.: codex:gpt-6.3-astra:high,agy). Substitui AGENT_RUN_PRIORITY.", func(value string) error {
		opts.Priority = value
		opts.PrioritySet = true
		return nil
	})

	flag.StringVar(
		&opts.StartAgent,
		"start",
		"",
		"Agente inicial: claude, codex ou agy",
	)

	flag.BoolVar(
		&opts.Status,
		"status",
		false,
		"Exibe login e cooldowns conhecidos",
	)

	flag.BoolVar(
		&opts.Doctor,
		"doctor",
		false,
		"Verifica dependências",
	)

	flag.BoolVar(
		&opts.Verbose,
		"verbose",
		false,
		"Exibe eventos adicionais",
	)

	flag.BoolVar(
		&opts.AutoFailover,
		"auto-failover",
		false,
		"Habilita troca automática por limite detectado",
	)

	flag.BoolVar(
		&opts.AutoContinue,
		"auto-continue",
		false,
		"Envia prompt de retomada ao iniciar o próximo agente",
	)

	flag.BoolVar(
		&opts.NoWait,
		"no-wait",
		false,
		"Encerra quando todos os agentes estão indisponíveis",
	)

	flag.BoolVar(
		&opts.Version,
		"version",
		false,
		"Exibe a versão",
	)

	flag.IntVar(
		&opts.MaxSwitches,
		"max-switches",
		maxSwitches,
		"Número máximo de trocas automáticas",
	)

	flag.DurationVar(
		&opts.MaxWait,
		"max-wait",
		maxWait,
		"Tempo máximo acumulado de espera",
	)

	flag.DurationVar(
		&opts.Cooldown,
		"cooldown",
		defaultCooldown,
		"Cooldown padrão quando o reset é desconhecido",
	)

	flag.Parse()

	opts.Prompt = strings.Join(flag.Args(), " ")

	return opts
}

func validateOptions(opts Options) error {
	if opts.StartAgent != "" && !validAgent(opts.StartAgent) {
		return fmt.Errorf(
			"agente inválido: %s",
			opts.StartAgent,
		)
	}

	if opts.AutoContinue && !opts.AutoFailover {
		return errors.New(
			"--auto-continue exige --auto-failover",
		)
	}

	if opts.MaxSwitches < 0 {
		return errors.New("--max-switches inválido")
	}

	if opts.MaxWait < 0 {
		return errors.New("--max-wait inválido")
	}

	if opts.Cooldown <= 0 || opts.Cooldown > 30*24*time.Hour {
		return errors.New("--cooldown inválido")
	}

	return nil
}

func validAgent(name string) bool {
	for _, agent := range agents {
		if agent == name {
			return true
		}
	}

	return false
}

func orderedAgents(opts *Options) ([]string, error) {
	list := opts.Priority
	if !opts.PrioritySet {
		list = os.Getenv("AGENT_RUN_PRIORITY")
		if list == "" {
			list = strings.Join(agents, ",")
		}
	}
	opts.Settings = make(map[string]selection)
	var order []string
	for raw := range strings.SplitSeq(list, ",") {
		parts := strings.Split(raw, ":")
		if len(parts) > 3 {
			return nil, fmt.Errorf("use agente[:modelo[:esforço]] em %q", raw)
		}
		name := strings.TrimSpace(parts[0])
		var s selection
		if len(parts) > 1 {
			s.model = strings.TrimSpace(parts[1])
		}
		if len(parts) > 2 {
			s.effort = strings.TrimSpace(parts[2])
		}
		opts.Settings[name] = s
		if !validAgent(name) {
			return nil, fmt.Errorf("agente inválido na prioridade: %q (use claude, codex ou agy)", name)
		}
		if slices.Contains(order, name) {
			return nil, fmt.Errorf("agente repetido na prioridade: %s", name)
		}
		order = append(order, name)
	}
	if first := opts.StartAgent; first != "" {
		// Um alias explícito pode incluir um agente ausente da preferência permanente.
		if opts.PrioritySet && !slices.Contains(order, first) {
			return nil, errors.New("--start deve estar na lista de --priority")
		}
		order = append([]string{first}, slices.DeleteFunc(order, func(name string) bool { return name == first })...)
	}
	for i, name := range order {
		if err := opts.resolve(name, i == 0); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// ============================================================
// LOG
// ============================================================

func logf(format string, args ...any) {
	message := fmt.Sprintf(format, args...)

	fmt.Fprintf(
		os.Stderr,
		"\r\n[%s] %s\r\n",
		appName,
		message,
	)
}

func debugf(opts Options, format string, args ...any) {
	if opts.Verbose {
		logf(format, args...)
	}
}

// ============================================================
// ESTADO PERSISTENTE
// ============================================================

type State struct {
	Cooldowns map[string]time.Time `json:"cooldowns"`
	UpdatedAt time.Time            `json:"updated_at"`
}

type StateStore struct {
	dir      string
	path     string
	lockPath string
}

func newStateStore() (*StateStore, error) {
	root := os.Getenv("XDG_STATE_HOME")

	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}

		root = filepath.Join(
			home,
			".local",
			"state",
		)
	}

	if !filepath.IsAbs(root) {
		return nil, errors.New(
			"XDG_STATE_HOME deve ser absoluto",
		)
	}

	dir := filepath.Join(root, appName)

	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}

	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}

	return &StateStore{
		dir:      dir,
		path:     filepath.Join(dir, "state.json"),
		lockPath: filepath.Join(dir, "state.lock"),
	}, nil
}

func (s *StateStore) withLock(
	fn func() error,
) error {
	file, err := os.OpenFile(
		s.lockPath,
		os.O_CREATE|os.O_RDWR,
		0600,
	)

	if err != nil {
		return err
	}

	defer file.Close()

	if err := unix.Flock(
		int(file.Fd()),
		unix.LOCK_EX,
	); err != nil {
		return err
	}

	defer unix.Flock(
		int(file.Fd()),
		unix.LOCK_UN,
	)

	return fn()
}

func (s *StateStore) readUnlocked() (State, error) {
	state := State{
		Cooldowns: make(map[string]time.Time),
	}

	data, err := os.ReadFile(s.path)

	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}

	if err != nil {
		return state, err
	}

	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf(
			"estado inválido em %s: %w",
			s.path,
			err,
		)
	}

	if state.Cooldowns == nil {
		state.Cooldowns = make(map[string]time.Time)
	}

	return state, nil
}

func (s *StateStore) Load() (State, error) {
	var state State

	err := s.withLock(func() error {
		var err error

		state, err = s.readUnlocked()

		return err
	})

	return state, err
}

func (s *StateStore) writeUnlocked(state State) error {
	state.UpdatedAt = time.Now().UTC()

	data, err := json.MarshalIndent(
		state,
		"",
		"  ",
	)

	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(
		s.dir,
		".state-*.tmp",
	)

	if err != nil {
		return err
	}

	tmpPath := tmp.Name()

	defer os.Remove(tmpPath)
	defer tmp.Close()

	if err := tmp.Chmod(0600); err != nil {
		return err
	}

	if _, err := tmp.Write(data); err != nil {
		return err
	}

	if err := tmp.Sync(); err != nil {
		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, s.path); err != nil {
		return err
	}

	dir, err := os.Open(s.dir)

	if err != nil {
		return err
	}

	defer dir.Close()

	return dir.Sync()
}

func (s *StateStore) SetCooldown(
	agent string,
	until time.Time,
) error {
	return s.withLock(func() error {
		state, err := s.readUnlocked()

		if err != nil {
			return err
		}

		// Não reduz um cooldown mais longo registrado
		// por outra instância do supervisor.
		if state.Cooldowns[agent].Before(until) {
			state.Cooldowns[agent] = until.UTC()
		}

		now := time.Now()

		for name, deadline := range state.Cooldowns {
			if !deadline.After(now) {
				delete(state.Cooldowns, name)
			}
		}

		return s.writeUnlocked(state)
	})
}

// ============================================================
// SELEÇÃO DE AGENTES
// ============================================================

func nextAvailable(
	state State,
	order []string,
) (string, time.Duration) {
	now := time.Now()

	var earliestAgent string
	var earliestTime time.Time

	for _, agent := range order {
		until := state.Cooldowns[agent]

		if until.IsZero() || !now.Before(until) {
			return agent, 0
		}

		if earliestTime.IsZero() ||
			until.Before(earliestTime) {
			earliestAgent = agent
			earliestTime = until
		}
	}

	return earliestAgent, earliestTime.Sub(now)
}

// ============================================================
// BUFFER LIMITADO
// ============================================================

type RingBuffer struct {
	mu   sync.Mutex
	data []byte
	max  int
}

func newRingBuffer(size int) *RingBuffer {
	return &RingBuffer{
		data: make([]byte, 0, size),
		max:  size,
	}
}

func (r *RingBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	n := len(p)

	if n >= r.max {
		r.data = append(
			r.data[:0],
			p[n-r.max:]...,
		)

		return n, nil
	}

	if len(r.data)+n > r.max {
		remove := len(r.data) + n - r.max

		copy(r.data, r.data[remove:])

		r.data = r.data[:len(r.data)-remove]
	}

	r.data = append(r.data, p...)

	return n, nil
}

func (r *RingBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return string(r.data)
}

func (r *RingBuffer) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.data = r.data[:0]
}

// ============================================================
// NORMALIZAÇÃO DO TERMINAL
// ============================================================

var (
	ansiCSI = regexp.MustCompile(
		`\x1b\[[0-?]*[ -/]*[@-~]`,
	)

	ansiOSC = regexp.MustCompile(
		`\x1b\][^\x07\x1b]*(\x07|\x1b\\)`,
	)

	controlChars = regexp.MustCompile(
		`[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]`,
	)

	whitespace = regexp.MustCompile(
		`\s+`,
	)
)

func normalizeOutput(value string) string {
	value = ansiOSC.ReplaceAllString(value, " ")
	value = ansiCSI.ReplaceAllString(value, "")
	value = controlChars.ReplaceAllString(value, "")

	value = strings.ReplaceAll(value, "’", "'")
	value = strings.ReplaceAll(value, "\r", "\n")

	return strings.TrimSpace(
		whitespace.ReplaceAllString(value, " "),
	)
}

// ============================================================
// PARSING DE COOLDOWN
// ============================================================

var (
	resetPrefix = regexp.MustCompile(
		`(?i)\b(resets?|try again|retry|available again)\s+in\s+`,
	)

	durationToken = regexp.MustCompile(
		`(?i)^(\d+)\s*(hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)`,
	)

	clockReset = regexp.MustCompile(
		`(?i)\b(resets?|try again|retry|available again)\s+(at\s+)?(\d{1,2})(:(\d{2}))?\s*(am|pm)\b`,
	)

	clock24Reset = regexp.MustCompile(
		`(?i)\b(resets?|try again|retry|available again)\s+at\s+(\d{1,2}):(\d{2})\b`,
	)
)

func parseRelativeDuration(
	output string,
) (time.Duration, bool) {
	index := resetPrefix.FindStringIndex(output)

	if index == nil {
		return 0, false
	}

	remaining := strings.TrimSpace(output[index[1]:])

	var total time.Duration
	var count int

	for count < 3 {
		match := durationToken.FindStringSubmatch(
			remaining,
		)

		if len(match) != 3 {
			break
		}

		value, err := strconv.ParseInt(
			match[1],
			10,
			64,
		)

		if err != nil || value > 2592000 {
			return 0, false
		}

		unit := strings.ToLower(match[2])

		var multiplier time.Duration

		switch unit[0] {
		case 'h':
			multiplier = time.Hour
		case 'm':
			multiplier = time.Minute
		case 's':
			multiplier = time.Second
		default:
			return 0, false
		}

		if value > int64(
			30*24*time.Hour/multiplier,
		) {
			return 0, false
		}

		total += time.Duration(value) * multiplier

		if total > 30*24*time.Hour {
			return 0, false
		}

		remaining = strings.TrimLeft(
			remaining[len(match[0]):],
			" ,",
		)

		if strings.HasPrefix(
			strings.ToLower(remaining),
			"and ",
		) {
			remaining = strings.TrimSpace(
				remaining[4:],
			)
		}

		count++
	}

	return total, total > 0
}

func parseClockDuration(
	output string,
	now time.Time,
) (time.Duration, bool) {
	var hour, minute int

	match := clockReset.FindStringSubmatch(output)

	if len(match) == 7 {
		hour, _ = strconv.Atoi(match[3])
		minute, _ = strconv.Atoi(match[5])

		if hour < 1 || hour > 12 ||
			minute > 59 {
			return 0, false
		}

		hour %= 12

		if strings.EqualFold(match[6], "pm") {
			hour += 12
		}
	} else {
		match = clock24Reset.FindStringSubmatch(
			output,
		)

		if len(match) != 4 {
			return 0, false
		}

		hour, _ = strconv.Atoi(match[2])
		minute, _ = strconv.Atoi(match[3])

		if hour > 23 || minute > 59 {
			return 0, false
		}
	}

	target := time.Date(
		now.Year(),
		now.Month(),
		now.Day(),
		hour,
		minute,
		0,
		0,
		now.Location(),
	)

	if !target.After(now) {
		target = target.AddDate(0, 0, 1)
	}

	return target.Sub(now), true
}

func parseCooldown(
	output string,
	fallback time.Duration,
) time.Duration {
	if duration, ok := parseRelativeDuration(
		output,
	); ok {
		return duration + resetGracePeriod
	}

	if duration, ok := parseClockDuration(
		output,
		time.Now(),
	); ok {
		return duration + resetGracePeriod
	}

	return fallback
}

// ============================================================
// DETECÇÃO DE LIMITES
// ============================================================

type Confidence int

const (
	ConfidenceNone Confidence = iota
	ConfidenceMedium
	ConfidenceHigh
)

type LimitEvent struct {
	Agent      string
	Confidence Confidence
	Cooldown   time.Duration
	Reason     string
}

var limitPatterns = map[string][]*regexp.Regexp{
	"claude": {
		regexp.MustCompile(
			`(?i)you've hit your (usage )?limit`,
		),
		regexp.MustCompile(
			`(?i)you have hit your (usage )?limit`,
		),
		regexp.MustCompile(
			`(?i)claude (ai )?usage limit reached`,
		),
		regexp.MustCompile(
			`(?i)you've reached your (weekly |session )?usage limit`,
		),
	},

	"codex": {
		regexp.MustCompile(
			`(?i)you've hit your usage limit`,
		),
		regexp.MustCompile(
			`(?i)you have reached your usage limit`,
		),
		regexp.MustCompile(
			`(?i)you've reached your usage limit`,
		),
		regexp.MustCompile(
			`(?i)codex usage limit reached`,
		),
	},

	"agy": {
		regexp.MustCompile(
			`(?i)you have exhausted your capacity`,
		),
		regexp.MustCompile(
			`(?i)you have reached the quota limit`,
		),
		regexp.MustCompile(
			`(?i)you have exhausted your quota`,
		),
		regexp.MustCompile(
			`(?i)you've reached your quota limit`,
		),
	},
}

var codexReset = regexp.MustCompile(`(?i)\b(?:resets?|try again|retry|available again)\s+(?:in\s+\d+|at\s+\d|\d{1,2}:\d{2}|on\s+\w+\s+\d)`)

var resetEvidence = regexp.MustCompile(
	`(?i)\b(resets?|try again in|try again at|retry in|available again)\b`,
)

func detectLimit(
	agent string,
	output string,
	fallback time.Duration,
) (LimitEvent, bool) {
	normalized := normalizeOutput(output)

	// Analisa somente o trecho mais recente.
	if len(normalized) > 4096 {
		normalized = normalized[len(normalized)-4096:]
	}

	for _, pattern := range limitPatterns[agent] {
		matches := pattern.FindAllStringIndex(
			normalized,
			-1,
		)

		if len(matches) == 0 {
			continue
		}

		last := matches[len(matches)-1]

		relevant := normalized[last[0]:]

		if len(relevant) > 512 {
			relevant = relevant[:512]
		}

		confidence := ConfidenceMedium

		evidence := resetEvidence
		if agent == "codex" {
			evidence = codexReset
		}
		if evidence.MatchString(relevant) {
			confidence = ConfidenceHigh
		}

		return LimitEvent{
			Agent:      agent,
			Confidence: confidence,
			Cooldown: parseCooldown(
				relevant,
				fallback,
			),
			Reason: "Possível limite de assinatura",
		}, true
	}

	return LimitEvent{}, false
}

// ============================================================
// CONSTRUÇÃO DO COMANDO
// ============================================================

//go:embed workflow.txt
var workflow string

// Preserve interactive startup when the CLI supports session instructions.
func withWorkflow(args []string, agent, prompt string) []string {
	if prompt == "" {
		switch agent {
		case "codex":
			return append(args, "-c", "developer_instructions="+strconv.Quote(workflow))
		case "claude":
			return append(args, "--append-system-prompt", workflow)
		case "agy":
			prompt = "Aguarde o próximo pedido do usuário sem executar nenhuma ação agora."
		}
	}
	if agent == "agy" {
		args = append(args, "--prompt-interactive")
	}
	return append(args, workflow+"\nPedido atual:\n"+prompt)
}

func buildCommand(
	agent string,
	prompt string,
	settings selection,
) (*exec.Cmd, error) {
	if !validAgent(agent) {
		return nil, fmt.Errorf(
			"agente inválido: %s",
			agent,
		)
	}

	args := []string{
		"run",
		"--yolo",
		"--no-exit-prompt",
		agent,
	}

	args = append(args, settings.args(agent)...)
	args = withWorkflow(args, agent, prompt)

	cmd := exec.Command(
		"ai-memory",
		args...,
	)

	cmd.Env = os.Environ()

	return cmd, nil
}

// ============================================================
// GERENCIAMENTO DE PROCESSOS
// ============================================================

func signalProcessGroup(
	cmd *exec.Cmd,
	sig syscall.Signal,
) error {
	if cmd.Process == nil {
		return nil
	}

	pid := cmd.Process.Pid

	if pid <= 1 {
		return errors.New("PID inválido")
	}

	// pty.Start cria uma nova sessão com Setsid.
	err := unix.Kill(-pid, sig)

	if errors.Is(err, unix.ESRCH) {
		return nil
	}

	return err
}

func stopSession(
	cmd *exec.Cmd,
	waitCh <-chan error,
) error {
	if err := signalProcessGroup(
		cmd,
		syscall.SIGINT,
	); err != nil {
		return err
	}

	select {
	case <-waitCh:
		return nil

	case <-time.After(interruptTimeout):
	}

	if err := signalProcessGroup(
		cmd,
		syscall.SIGTERM,
	); err != nil {
		return err
	}

	select {
	case <-waitCh:
		return nil

	case <-time.After(terminateTimeout):
	}

	if err := signalProcessGroup(
		cmd,
		syscall.SIGKILL,
	); err != nil {
		return err
	}

	select {
	case <-waitCh:
		return nil

	case <-time.After(3 * time.Second):
		return errors.New(
			"não foi possível confirmar o encerramento",
		)
	}
}

// ============================================================
// PTY
// ============================================================

type SessionResult struct {
	Limited bool
	Event   LimitEvent
	Err     error
}

func writeAll(
	file *os.File,
	data []byte,
) error {
	for len(data) > 0 {
		n, err := file.Write(data)

		if err != nil {
			return err
		}

		if n == 0 {
			return io.ErrShortWrite
		}

		data = data[n:]
	}

	return nil
}

func runAgentSession(
	ctx context.Context,
	agent string,
	prompt string,
	opts Options,
) SessionResult {
	cmd, err := buildCommand(agent, prompt, opts.Settings[agent])

	if err != nil {
		return SessionResult{Err: err}
	}

	ptmx, err := pty.Start(cmd)

	if err != nil {
		return SessionResult{
			Err: fmt.Errorf(
				"erro ao iniciar %s: %w",
				agent,
				err,
			),
		}
	}

	defer ptmx.Close()

	waitCh := make(chan error, 1)

	go func() {
		waitCh <- cmd.Wait()
	}()

	finished := false

	defer func() {
		if !finished {
			if stopErr := stopSession(
				cmd,
				waitCh,
			); stopErr != nil {
				logf(
					"Falha ao encerrar sessão: %v",
					stopErr,
				)
			}
		}
	}()

	stdinFD := int(os.Stdin.Fd())
	ptyFD := int(ptmx.Fd())

	oldState, err := term.MakeRaw(stdinFD)

	if err != nil {
		return SessionResult{Err: err}
	}

	defer func() {
		_ = term.Restore(stdinFD, oldState)
	}()

	_ = pty.InheritSize(os.Stdin, ptmx)

	winch := make(chan os.Signal, 1)

	signal.Notify(winch, syscall.SIGWINCH)

	defer signal.Stop(winch)

	rb := newRingBuffer(maxBufferSize)

	pollFDs := []unix.PollFd{
		{
			Fd:     int32(stdinFD),
			Events: unix.POLLIN,
		},
		{
			Fd:     int32(ptyFD),
			Events: unix.POLLIN,
		},
	}

	keyboard := make([]byte, 4096)
	output := make([]byte, 16384)

	var candidate *LimitEvent
	var candidateAt time.Time

	var exitErr error
	var exited bool
	var exitAt time.Time

	mediumReported := false
	ptyClosed := false

	for {
		select {
		case <-ctx.Done():
			return SessionResult{
				Err: ctx.Err(),
			}

		case <-winch:
			_ = pty.InheritSize(os.Stdin, ptmx)

		default:
		}

		if !exited {
			select {
			case exitErr = <-waitCh:
				exited = true
				finished = true
				exitAt = time.Now()

			default:
			}
		}

		if exited && (ptyClosed ||
			time.Since(exitAt) > 500*time.Millisecond) {

			if opts.AutoFailover &&
				candidate != nil &&
				candidate.Confidence == ConfidenceHigh &&
				exitErr != nil && (agent != "codex" || !codexAvailable(ctx)) {

				return SessionResult{
					Limited: true,
					Event:   *candidate,
				}
			}

			return SessionResult{
				Err: exitErr,
			}
		}

		if !exited &&
			candidate != nil &&
			opts.AutoFailover &&
			candidate.Confidence == ConfidenceHigh &&
			time.Since(candidateAt) >= confirmationDelay {

			if agent == "codex" && codexAvailable(ctx) {
				candidate = nil
				rb.Reset()
				debugf(opts, "Codex confirmou cota disponível. Alerta descartado.")
				continue
			}

			logf(
				"Limite provável em %s. Encerrando sessão.",
				agent,
			)

			stopErr := stopSession(cmd, waitCh)

			finished = true

			if stopErr != nil {
				return SessionResult{
					Err: stopErr,
				}
			}

			return SessionResult{
				Limited: true,
				Event:   *candidate,
			}
		}

		if ptyClosed {
			select {
			case <-ctx.Done():
				return SessionResult{
					Err: ctx.Err(),
				}

			case <-time.After(50 * time.Millisecond):
				continue
			}
		}

		if exited {
			pollFDs[0].Fd = -1
		}

		_, err := unix.Poll(
			pollFDs,
			pollInterval,
		)

		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil {
			return SessionResult{Err: err}
		}

		// Apenas este loop lê os.Stdin.
		if pollFDs[0].Revents&unix.POLLIN != 0 {
			n, readErr := unix.Read(
				stdinFD,
				keyboard,
			)

			if errors.Is(readErr, unix.EINTR) {
				continue
			}

			if readErr != nil {
				return SessionResult{
					Err: readErr,
				}
			}

			if n == 0 {
				return SessionResult{}
			}

			// Qualquer interação do usuário cancela
			// uma detecção ainda pendente.
			if candidate != nil {
				candidate = nil
				rb.Reset()
				mediumReported = false

				debugf(
					opts,
					"Detecção cancelada por interação do usuário.",
				)
			}

			if err := writeAll(
				ptmx,
				keyboard[:n],
			); err != nil {
				return SessionResult{
					Err: err,
				}
			}
		}

		if pollFDs[0].Revents&(unix.POLLHUP|
			unix.POLLERR|
			unix.POLLNVAL) != 0 {

			return SessionResult{
				Err: errors.New(
					"terminal de entrada desconectado",
				),
			}
		}

		// Leitura do PTY e detecção em tempo real.
		if pollFDs[1].Revents&(unix.POLLIN|
			unix.POLLHUP|
			unix.POLLERR) != 0 {

			n, readErr := unix.Read(
				ptyFD,
				output,
			)

			if n > 0 {
				chunk := output[:n]

				if err := writeAll(
					os.Stdout,
					chunk,
				); err != nil {
					return SessionResult{
						Err: err,
					}
				}

				_, _ = rb.Write(chunk)

				event, detected := detectLimit(
					agent,
					rb.String(),
					opts.Cooldown,
				)

				if detected {
					if event.Confidence == ConfidenceHigh {
						if candidate == nil {
							candidateAt = time.Now()

							if opts.AutoFailover {
								logf(
									"Possível limite em %s. Digite para cancelar a troca.",
									agent,
								)
							} else {
								logf(
									"Possível limite em %s. Modo de observação.",
									agent,
								)
							}
						}

						candidate = &event
					} else if candidate != nil {
						candidate = nil
					} else if !mediumReported {
						mediumReported = true

						debugf(
							opts,
							"Indício de limite sem confirmação suficiente.",
						)
					}
				} else if candidate != nil {
					candidate = nil
				}
			}

			if errors.Is(readErr, unix.EINTR) ||
				errors.Is(readErr, unix.EAGAIN) {
				continue
			}

			if errors.Is(readErr, unix.EIO) ||
				errors.Is(readErr, io.EOF) ||
				(n == 0 && readErr == nil) {

				ptyClosed = true
				continue
			}

			if readErr != nil {
				return SessionResult{
					Err: readErr,
				}
			}
		}

		if pollFDs[1].Revents&unix.POLLNVAL != 0 {
			return SessionResult{
				Err: errors.New("PTY inválido"),
			}
		}
	}
}

// ============================================================
// STATUS
// ============================================================

type loginState string

const (
	signedIn     loginState = "AUTENTICADO"
	signedOut    loginState = "DESCONECTADO"
	unknownLogin loginState = "INDETERMINADO"
	missingCLI   loginState = "-"
)

var loginCommands = map[string]struct{ check, login []string }{
	"claude": {[]string{"auth", "status", "--json"}, []string{"auth", "login"}},
	"codex":  {[]string{"login", "status"}, []string{"login"}},
	"agy":    {[]string{"login", "--status"}, []string{"login"}},
}

func checkLogin(ctx context.Context, agent string) loginState {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, agent, loginCommands[agent].check...)
	cmd.WaitDelay = time.Second
	var out []byte
	var err error
	if agent == "claude" {
		out, err = cmd.Output()
	} else {
		out, err = cmd.CombinedOutput()
	}
	if errors.Is(err, exec.ErrNotFound) {
		return missingCLI
	}
	if ctx.Err() != nil || cmd.ProcessState == nil {
		return unknownLogin
	}
	code := cmd.ProcessState.ExitCode()
	if agent == "claude" {
		var status struct{ LoggedIn *bool }
		if json.Unmarshal(out, &status) != nil || status.LoggedIn == nil {
			return unknownLogin
		}
		if !*status.LoggedIn && (code == 0 || code == 1) {
			return signedOut
		}
	} else if code == 1 {
		msg := strings.ToLower(string(out))
		if (agent == "codex" && strings.Contains(msg, "not logged in")) ||
			(agent == "agy" && strings.Contains(msg, "not signed in")) {
			return signedOut
		}
	}
	if err == nil {
		return signedIn
	}
	return unknownLogin
}

func checkLogins(ctx context.Context, order []string) []loginState {
	states := make([]loginState, len(order))
	var wg sync.WaitGroup
	for i, agent := range order {
		wg.Go(func() { states[i] = checkLogin(ctx, agent) })
	}
	wg.Wait()
	return states
}

func offerLogin(ctx context.Context, agent string) loginState {
	args := loginCommands[agent].login
	fmt.Fprintf(os.Stderr, "[%s] %s desconectado. Executar %s %s agora? [S/n] ", appName, agent, agent, strings.Join(args, " "))
	answer := make(chan bool, 1)
	go func() {
		reply, err := bufio.NewReader(os.Stdin).ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(reply)) {
		case "", "s", "sim", "y", "yes":
			answer <- err == nil
		default:
			answer <- false
		}
	}()
	select {
	case <-ctx.Done():
		return unknownLogin
	case yes := <-answer:
		if !yes {
			return signedOut
		}
	}
	cmd := exec.CommandContext(ctx, agent, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		logf("Login de %s terminou com erro: %v", agent, err)
	}
	state := checkLogin(ctx, agent)
	logf("%s após login: %s", agent, state)
	return state
}

func printStatus(
	store *StateStore,
	opts Options,
) error {
	state, err := store.loadForSelection(context.Background(), opts.Order)

	if err != nil {
		return err
	}

	now := time.Now()

	fmt.Printf(
		"\n%-9s %-24s %-11s %-15s %-14s %s\n",
		"AGENT", "MODEL", "EFFORT", "LOGIN",
		"STATUS",
		"AVAILABLE",
	)

	fmt.Println(strings.Repeat("-", 99))

	order := opts.Order
	logins := checkLogins(context.Background(), order)
	for i, agent := range order {
		until := state.Cooldowns[agent]

		status := "SEM BLOQUEIO"
		available := "Agora"
		if logins[i] != signedIn {
			available = "-"
		}

		if until.After(now) {
			status = "COOLDOWN"

			available = until.Local().Format(
				"02/01/2006 15:04:05",
			)
		}

		if logins[i] == missingCLI {
			status = "AUSENTE"
			available = "-"
		}

		fmt.Printf(
			"%-9s %-24s %-11s %-15s %-14s %s\n",
			agent, nativeDefault(opts.Settings[agent].model), nativeDefault(opts.Settings[agent].effort), logins[i],
			status,
			available,
		)
	}

	fmt.Printf(
		"\nEstado: %s\n",
		store.path,
	)

	fmt.Println(
		"nativo = configuração da CLI. Login informado pelas CLIs. Cooldown local do Codex conferido com a CLI quando disponível.",
	)

	return nil
}

// ============================================================
// DIAGNÓSTICO
// ============================================================

func doctor(store *StateStore) error {
	fmt.Printf(
		"\n%s %s - Diagnóstico\n\n",
		appName,
		version,
	)

	required := []string{
		"ai-memory",
		"git",
		"claude",
		"codex",
		"agy",
	}

	failed := false

	for _, name := range required {
		path, err := exec.LookPath(name)

		if err != nil {
			fmt.Printf(
				"[ERRO] %-12s Não encontrado\n",
				name,
			)

			failed = true
			continue
		}

		fmt.Printf(
			"[ OK ] %-12s %s\n",
			name,
			path,
		)
	}

	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Println("[ OK ] Terminal interativo")
	} else {
		fmt.Println("[ERRO] Stdin não é um terminal")
		failed = true
	}

	if os.Getenv("TMUX") != "" {
		fmt.Println("[ OK ] Sessão tmux detectada")
	} else {
		fmt.Println("[INFO] Executando fora do tmux")
	}

	if _, err := store.Load(); err != nil {
		fmt.Printf(
			"[ERRO] Estado persistente: %v\n",
			err,
		)

		failed = true
	} else {
		fmt.Println("[ OK ] Estado persistente")
	}

	cwd, err := os.Getwd()

	if err == nil {
		fmt.Printf(
			"[INFO] Diretório: %s\n",
			cwd,
		)
	}

	if gitRoot, err := exec.Command(
		"git",
		"rev-parse",
		"--show-toplevel",
	).Output(); err == nil {

		fmt.Printf(
			"[ OK ] Git: %s\n",
			strings.TrimSpace(string(gitRoot)),
		)
	} else {
		fmt.Println("[INFO] Fora de um repositório Git")
	}

	fmt.Println(
		"[INFO] Autenticações e quotas não foram consultadas.",
	)

	if failed {
		return errors.New(
			"uma ou mais verificações falharam",
		)
	}

	return nil
}

// ============================================================
// ESPERA POR RENOVAÇÃO DE QUOTA
// ============================================================

func waitForAgent(
	ctx context.Context,
	store *StateStore,
	order []string,
	budget time.Duration,
) error {
	deadline := time.Now().Add(budget)

	ticker := time.NewTicker(time.Second)

	defer ticker.Stop()

	defer fmt.Fprint(
		os.Stderr,
		"\r\033[K",
	)

	for {
		state, err := store.Load()

		if err != nil {
			return err
		}

		agent, remaining := nextAvailable(
			state,
			order,
		)

		if remaining <= 0 {
			return nil
		}

		if !time.Now().Before(deadline) {
			return errors.New(
				"tempo máximo de espera atingido",
			)
		}

		fmt.Fprintf(
			os.Stderr,
			"\r\033[K[%s] Aguardando %s por %s. Ctrl+C para sair.",
			appName,
			agent,
			remaining.Round(time.Second),
		)

		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-ticker.C:
		}
	}
}

// ============================================================
// SUPERVISOR
// ============================================================

func supervise(
	ctx context.Context,
	store *StateStore,
	opts Options,
) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) ||
		!term.IsTerminal(int(os.Stdout.Fd())) {

		return errors.New(
			"é necessário um terminal interativo",
		)
	}

	if _, err := exec.LookPath("ai-memory"); err != nil {
		return errors.New(
			"ai-memory não encontrado no PATH",
		)
	}

	order := opts.Order

	available := make([]string, 0, len(order))

	logins := checkLogins(ctx, order)
	for i, agent := range order {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		login := logins[i]
		logf("%s: %s", agent, login)
		if login == signedOut {
			login = offerLogin(ctx, agent)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if login == signedOut {
			if !opts.AutoFailover && agent == order[0] {
				return fmt.Errorf("%s desconectado", agent)
			}
			continue
		}
		if login == unknownLogin {
			logf("Não foi possível verificar %s. A própria CLI verificará ao iniciar.", agent)
		}
		if login != missingCLI {
			available = append(available, agent)
		} else {
			logf(
				"Agente %s não encontrado. Ignorando.",
				agent,
			)
		}
	}

	if len(available) == 0 {
		return errors.New(
			"nenhum agente disponível",
		)
	}

	order = available

	switches := 0
	waitBudget := opts.MaxWait
	resuming := false

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		state, err := store.loadForSelection(ctx, order)

		if err != nil {
			return err
		}

		agent, remaining := nextAvailable(
			state,
			order,
		)

		if remaining > 0 {
			if opts.NoWait {
				return errors.New(
					"todos os agentes estão em cooldown",
				)
			}

			if waitBudget <= 0 {
				return errors.New(
					"orçamento de espera esgotado",
				)
			}

			started := time.Now()

			err := waitForAgent(
				ctx,
				store,
				order,
				waitBudget,
			)

			waitBudget -= time.Since(started)

			if err != nil {
				return err
			}

			continue
		}

		if resuming || waitBudget < opts.MaxWait {
			login := checkLogin(ctx, agent)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logf("%s: %s", agent, login)
			if login == signedOut || login == missingCLI {
				logf("Ignorando %s nesta sessão.", agent)
				for i, name := range order {
					if name == agent {
						order = append(order[:i], order[i+1:]...)
						break
					}
				}
				if len(order) == 0 || !opts.AutoFailover {
					return errors.New("nenhum agente disponível para iniciar")
				}
				continue
			}
		}

		var prompt string

		if resuming {
			if opts.AutoContinue {
				prompt = continuePrompt
			}
		} else {
			prompt = opts.Prompt
		}

		logf(
			"Iniciando %s via ai-memory run.",
			agent,
		)

		if resuming && opts.AutoContinue {
			logf(
				"Retomada solicitada via argumento de inicialização.",
			)
		}

		debugf(
			opts,
			"Trocas realizadas: %d/%d",
			switches,
			opts.MaxSwitches,
		)

		result := runAgentSession(
			ctx,
			agent,
			prompt,
			opts,
		)

		if err := ctx.Err(); err != nil {
			return err
		}

		if !result.Limited {
			return result.Err
		}

		until := time.Now().Add(
			result.Event.Cooldown,
		)

		if err := store.SetCooldown(
			agent,
			until,
		); err != nil {
			return fmt.Errorf(
				"erro ao persistir cooldown: %w",
				err,
			)
		}

		logf(
			"%s em cooldown até %s.",
			agent,
			until.Local().Format(
				"02/01/2006 15:04:05",
			),
		)

		if switches >= opts.MaxSwitches {
			return errors.New(
				"limite máximo de trocas atingido",
			)
		}

		switches++
		resuming = true

		logf(
			"Procurando o próximo agente disponível.",
		)
	}
}

// ============================================================
// ENTRYPOINT
// ============================================================

func run() int {
	opts := parseOptions()

	if opts.Version {
		fmt.Printf(
			"%s %s\n",
			appName,
			version,
		)

		return 0
	}

	if err := validateOptions(opts); err != nil {
		logf("Erro de configuração: %v", err)
		return 2
	}

	if !opts.Doctor {
		order, err := orderedAgents(&opts)
		if err != nil {
			logf("Erro de configuração: %v", err)
			return 2
		}
		opts.Order = order
		if opts.Models {
			if err := listModels(order); err != nil {
				logf("%v", err)
				return 1
			}
			return 0
		}
	}
	store, err := newStateStore()

	if err != nil {
		logf(
			"Erro ao inicializar estado: %v",
			err,
		)

		return 1
	}

	if opts.Status {
		if err := printStatus(store, opts); err != nil {
			logf("Erro: %v", err)
			return 1
		}

		return 0
	}

	if opts.Doctor {
		if err := doctor(store); err != nil {
			logf("Erro: %v", err)
			return 1
		}

		return 0
	}

	ctx, stop := signal.NotifyContext(
		context.Background(),
		syscall.SIGINT,
		syscall.SIGTERM,
		syscall.SIGHUP,
	)

	defer stop()

	err = supervise(ctx, store, opts)

	if errors.Is(err, context.Canceled) {
		logf("Supervisor interrompido.")
		return 130
	}

	if err != nil {
		logf("Erro: %v", err)

		var exitErr *exec.ExitError

		if errors.As(err, &exitErr) {
			if code := exitErr.ExitCode(); code > 0 {
				return code
			}
		}

		return 1
	}

	logf("Sessão encerrada normalmente.")

	return 0
}

func main() {
	os.Exit(run())
}
