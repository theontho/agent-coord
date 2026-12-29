# `agent-coord` Agent Eval Suite

Reproducible evaluation harness built from real recurring fleet failures and git history in `agent-coord`.

## Layout

- `config.json` — editable paths to repo `AGENTS.md`, skills directories, optional tool files, default `agy` model (`gemini-4-carbon-high`), concurrency (`4`), timeout, and optional `system_overlay.md`.
- `cases.json` — structured failure cases with isolated `fixture_files` and deterministic `checks` (file checks, regex checks, command checks, post-run hidden test injection, and `agy` transcript JSONL inspection).
- `run_eval.py` — standalone, stdlib-only Python 3.10+ parallel runner.
- `results/` — saved JSON evaluation scoreboards (`<tag>.json`).

## Running Evals

From the repository root:

```bash
# Run the full suite (4 parallel workers, default model gemini-4-carbon-high)
python3 evals/agent-eval/run_eval.py --tag baseline

# Run a subset of cases while iterating
python3 evals/agent-eval/run_eval.py --tag debug --cases agent_coord_cli_flag_order,pr_coord_cli_and_dataformat

# Override model or concurrency, or keep temp sandboxes for inspection
python3 evals/agent-eval/run_eval.py --tag iter1 --model gemini-4-carbon-high --workers 4 --keep-tmp

# Compare two saved runs
python3 evals/agent-eval/run_eval.py --compare baseline final
```

## Editing Cases or Iterating on Guidance

1. Edit `AGENTS.md`, `.agents/skills/`, or repo CLI hints/scripts directly in the repository.
2. Optionally create `evals/agent-eval/system_overlay.md` to test prompt additions before committing them to `AGENTS.md` (appended to each temp sandbox's `AGENTS.md` automatically when non-empty).
3. Add or refine cases in `cases.json` and re-run `run_eval.py --tag <name>` to verify score improvements.
4. Keep committed results in `results/` free of absolute local user paths or secrets.
