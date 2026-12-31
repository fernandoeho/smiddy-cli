# Smiddy CLI

**Runs the [Smiddy](https://github.com/fernandoeho/smiddy) pipeline with Claude, from request to reviewed code.**

You describe what you want. Smiddy CLI takes it through five phases, changes the files in your project, runs your tests and checks a gate between each phase.

```
requirements → design → build ⇄ review → docs
```

It uses the same prompts, specs, gates and state file as the Smiddy framework, so you can start a spec here and finish it in Claude Code or Copilot, or the other way round.

---

## Requirements

- An Anthropic account for the API. Sign in with `ant auth login` ([Anthropic CLI](https://platform.claude.com/docs/en/cli-sdks-libraries/cli/quickstart)) or set `ANTHROPIC_API_KEY`
- Python 3.10+ for the framework's gate checker
- Git, for `smiddy init`

## Installation

Download a build from [Releases](https://github.com/fernandoeho/smiddy-cli/releases), or install with Go 1.26.2 or newer:

```bash
go install github.com/fernandoeho/smiddy-cli/cmd/smiddy@latest
```

---

## Quickstart

```bash
git switch -c csv-export    # work on a branch

smiddy init                 # install the framework into .smiddy/
# set test_command in .smiddy/config.yml, e.g. "go test ./..."
smiddy setup                # describe your product

smiddy new "CSV export" --request "Let users download their orders as CSV"
smiddy run
```

Smiddy stops after each phase so you can read the result, and asks before going on. If you stop, or a phase is blocked, `smiddy run` continues from there.

For a bug, use the shorter workflow, which skips design and needs a regression test:

```bash
smiddy new "Export drops last row" --bug --request "Exporting 3 rows gives 2"
```

## Commands

| Command | Description |
|---|---|
| `smiddy init` | Install the framework into `.smiddy/`. Existing files are kept. `--upgrade` replaces prompts, gates, templates, docs and tools, and keeps your context, specs, decisions and standards |
| `smiddy setup` | Fill in `.smiddy/context/product.md` by answering questions |
| `smiddy new <name>` | Create a spec. `--request` or `--request-file` describes it, `--bug` uses the bug-fix workflow |
| `smiddy run [spec]` | Run the remaining phases. `--yes` does not ask between phases |
| `smiddy status` | Show every spec, its phase and its estimated cost |
| `smiddy clean` | Delete the transcripts of finished specs |

---

## How a phase finishes

Claude cannot declare a phase done by saying so. It has to call a tool, and the CLI then checks:

- **Every phase:** the framework's gate checker passes.
- **Build and Docs:** your test command passes.
- **Review:** the report has one clear decision. `Changes required` sends the work back to Build with the report.

Claude sees what failed and can fix it. After five rejected attempts, or `max_iterations` review rounds, the run stops and tells you why.

## Configuration

`.smiddy/config.yml`:

| Setting | Default | Description |
|---|---|---|
| `model` | `claude-opus-5-6` | Any Claude model ID that supports tool use |
| `effort` | `medium` | `low`, `medium`, `high`, `xhigh` or `max`. Leave empty for models without effort support |
| `test_command` | none | Runs in your shell from the project root. Required from the Build phase on |
| `max_iterations` | `5` | Build and review rounds per run |
| `max_turns` | `100` | Model calls per phase |
| `knowledge_base` | off | See below |

Claude Opus 5.6 is not available to organizations with zero data retention. Choose another model if that applies to you.

### BrainHub (optional)

The CLI can look up past decisions on a BrainHub server during Requirements and Design:

```yaml
knowledge_base:
  url: https://brains.example.com/mcp
  token_env: BRAIN_TOKEN
  brains: [my-project]
  propose_notes: true
```

The token is read from the environment variable you name. Claude only gets the tools that read, plus `capture_note` in the Docs phase if `propose_notes` is on. Those notes are always drafts for a person to review. If the server can't be reached, the run continues without it.

---

## What Claude can and cannot do

- It can read files in your project, and those contents are sent to the Claude API. `.git`, `.env` files and common key files are left out.
- Requirements and Design can write only the spec and design documents. Build and Docs can change any project file outside `.smiddy/`. Review cannot change anything.
- It has no shell. The only command it can run is your `test_command`.

**This is not a sandbox.** Your tests run code that Claude wrote, with your permissions. The CLI removes its own API credentials from the tests' environment, but nothing else. Work on a branch, read the diff, and use a container if you need real isolation.

Transcripts are saved in `.smiddy/runs/`, which Git ignores. They can quote your files.

Costs are estimates from list prices built into the CLI. Your Anthropic Console has the real numbers.

---

## Upgrading from 0.1

0.1 kept its own format in `.smiddy/sprints/`, which this version does not read. Run `smiddy init` to add the framework next to it, move anything useful from `project-goals.md` and `project-map.md` into `.smiddy/context/`, and create specs with `smiddy new`. Nothing from 0.1 is deleted.

## Development

```bash
git clone https://github.com/fernandoeho/smiddy.git
git clone https://github.com/fernandoeho/smiddy-cli.git
cd smiddy-cli
go test ./...
```

The pipeline tests use the framework checkout next to this one, or the path in `SMIDDY_FRAMEWORK`. They do not call the Claude API. Pushing a `v*` tag builds a release for Linux, macOS and Windows.

## License

[MIT](LICENSE)
