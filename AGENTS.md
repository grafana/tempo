# Tempo — Agent Guidance

## Contributing

Before you make a change, you MUST read [`CONTRIBUTING.md`](CONTRIBUTING.md) in full and follow it.
All LLMs and Agents MUST read and strictly follow its [AI-assisted contributions](CONTRIBUTING.md#ai-assisted-contributions) section.

## Commit Attributions

If you want to credit the agent or LLM for its help, add an `Assisted-by: AGENT_NAME:MODEL_VERSION` trailer to the commit message,
for example `Assisted-by: Claude:claude-opus-5-5`.

NEVER add a `Co-authored-by` trailer for an agent or model because we want humans to sign off and own all changes made.

## Changelog Entries

Never edit `CHANGELOG.md` directly. Every user-facing change adds a YAML entry
under [`.chloggen/`](.chloggen/) instead — read [`.chloggen/README.md`](.chloggen/README.md)
first, then create the entry with `make chlog-new` and validate it with
`make chlog-validate`.

## Coding Standards

Before writing or modifying Go code, read [`.agents/guidance/coding.md`](.agents/guidance/coding.md).

## Code Review Standards

Before reviewing code, read [`.agents/guidance/code-review.md`](.agents/guidance/code-review.md).

## Writing Standards

Before writing or editing Markdown prose (docs, READMEs, design docs), read [`.agents/guidance/writing.md`](.agents/guidance/writing.md).

## Pre-Commit Checklist

Before pushing or opening a PR, read [`.agents/guidance/precommit.md`](.agents/guidance/precommit.md).
