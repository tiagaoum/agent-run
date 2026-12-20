# agent-run

O `agent-run` inicia Claude Code, Codex ou Antigravity CLI no terminal Linux
por meio do `ai-memory run`. Você escolhe a ordem dos agentes, o modelo e o
esforço de cada um. Se a sessão atingir um limite de uso, o programa pode
abrir o próximo agente disponível e pedir que ele retome a tarefa.

> [!WARNING]
> Toda sessão usa `ai-memory run --yolo`, que desativa as confirmações de
> permissão da CLI. Use apenas em projetos de confiança. Para conferir a
> configuração sem abrir uma sessão, execute `agent-run --status`.

## Instalação

Use Linux, um terminal interativo e Go 1.27.5 ou posterior. Tenha no
`PATH` o Git, o `ai-memory` com suporte a `run --yolo --no-exit-prompt`
e ao menos uma das CLIs `claude`, `codex` ou `agy`.

Na raiz deste repositório, execute:

```sh
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/agent-run" .
export PATH="$HOME/.local/bin:$PATH"
agent-run --doctor
agent-run --status
```

Para manter o caminho em novos terminais, adicione a linha de `export PATH`
ao arquivo de configuração do shell. O diagnóstico verifica as três CLIs e
retorna erro se alguma faltar. Você ainda pode usar as instaladas.

## Primeira sessão

```sh
# Abrir apenas o Codex
agent-run --priority codex

# Iniciar pelo Codex e permitir que o Claude retome a tarefa
agent-run --priority codex,claude --auto-failover --auto-continue \
  "Investigue a falha dos testes e valide a correção"

# Conferir os valores resolvidos antes de iniciar uma sessão
agent-run --status --priority codex::high,claude:opus:max
```

Coloque as opções antes da tarefa. Use `--` antes de um texto que comece
com hífen. Sem tarefa inicial, digite diretamente na sessão.

## Commits e pull requests

O [fluxo Git](workflow.txt) acompanha a abertura da sessão e a retomada
automática. O agente recebe instruções para trabalhar em uma branch da
tarefa, validar cada mudança coesa e registrar um Conventional Commit
descritivo, como `fix(auth): evita renovar tokens ainda válidos`.

Ao terminar o pedido, o agente deve publicar a branch e abrir ou atualizar
um único PR no GitHub com o motivo, as alterações e os testes. É necessário
acesso ao remoto. O agente deve informar o link e os commits ou explicar
o impedimento. Perguntas sem alterações dispensam commit e PR.

Essas instruções orientam o agente. O supervisor não cria commits nem publica
automaticamente ao encerrar o terminal. Peça explicitamente para manter
o trabalho local quando não quiser publicar.

Com uma tarefa inicial, as instruções acompanham o texto enviado. Sem
tarefa, o Codex usa `developer_instructions` apenas nessa sessão, o que
substitui um valor personalizado dessa opção. O Claude recebe instruções
adicionais e o Antigravity recebe uma mensagem inicial para aguardar o pedido.

## Escolha dos agentes

- `--priority` define a lista completa, sem repetições. O formato é
  `agente[:modelo[:esforço]]`. Use `codex::high` para definir só o esforço.
- A lista da linha de comando substitui `AGENT_RUN_PRIORITY`. Sem ambas,
  a ordem é `claude,codex,agy`.
- `--start` move um agente para o início. Pode acrescentá-lo à lista do
  ambiente. Quando você passa `--priority`, ele precisa constar nessa lista.
- `--model` e `--effort` valem apenas para o primeiro agente após aplicar
  `--start`. Se ele estiver bloqueado, os demais mantêm suas configurações.

Para cada campo, o programa usa o primeiro valor definido entre a opção
individual, o item da lista de prioridade, a variável específica do agente
e o padrão da própria CLI. Consulte `agent-run --models` para conferir
modelos e esforços. As combinações disponíveis dependem da CLI e da conta.

## Configuração opcional no Zsh

Exemplo para `~/.zshrc`. Ajuste os modelos conforme seu acesso. Os aliases
são opcionais e precisam ser definidos no shell.

```zsh
export AGENT_RUN_PRIORITY="codex,agy,claude"
export AGENT_RUN_CODEX_MODEL="gpt-6.3-astra"
export AGENT_RUN_CODEX_EFFORT="high"
export AGENT_RUN_AGY_MODEL="gemini-4-neon-xhigh"
export AGENT_RUN_AGY_EFFORT="xhigh"
export AGENT_RUN_CLAUDE_MODEL="opus"
export AGENT_RUN_CLAUDE_EFFORT="max"

alias arun='agent-run --auto-failover --auto-continue'
alias arcodex='agent-run --start codex --auto-failover --auto-continue'
alias arclaude='agent-run --start claude --auto-failover --auto-continue'
alias aragy='agent-run --start agy --auto-failover --auto-continue'
alias arstatus='agent-run --status'
alias armodels='agent-run --models'
alias ardoctor='agent-run --doctor'
alias arhelp='agent-run --help'
```

Recarregue com `source ~/.zshrc`. Confira a ordem com `arstatus` e inicie
uma sessão com `arun`.

## Login e limites de uso

Ao abrir uma sessão, o programa consulta o login dos agentes selecionados.
Se algum estiver desconectado, pressione Enter para entrar ou `n` para
recusar. Uma consulta inconclusiva permite que a própria CLI verifique
o acesso. O status mostra os bloqueios locais. Quando há um bloqueio ativo do Codex,
o status e a seleção consultam as janelas de uso via `codex app-server`.
Se ambas indicarem cota disponível, o programa remove o bloqueio do Codex.
Uma resposta incompleta ou indisponível preserva o bloqueio. A mesma
verificação protege a sessão antes de uma troca por limite detectado.

| Opção | Comportamento | Padrão |
| --- | --- | --- |
| `--auto-failover` | Troca de agente ao detectar um limite com evidência de renovação da cota | Desativado |
| `--auto-continue` | Envia uma instrução de retomada ao próximo agente. Exige `--auto-failover` | Desativado |
| `--max-switches` | Limita as trocas por execução | `6` |
| `--cooldown` | Define o bloqueio quando o horário de renovação é incerto | `30m` |
| `--max-wait` | Limita a espera acumulada quando todos estão bloqueados | `6h` |
| `--no-wait` | Encerra se todos estiverem em cooldown | Desativado |

A retomada envia uma orientação ao próximo agente. A continuidade depende
do contexto disponível no projeto e no `ai-memory`. Os bloqueios ficam em
`$XDG_STATE_HOME/agent-run/state.json` ou, por padrão,
`~/.local/state/agent-run/state.json`.

Consulte [a ajuda completa](help.txt) ou execute `agent-run --help`.

## Desenvolvimento

```sh
go test ./...
go vet ./...
go run . --help
```

O arquivo [help.txt](help.txt) é incorporado ao binário durante a compilação.
Ao adicionar opções, atualize a ajuda e recompile.
