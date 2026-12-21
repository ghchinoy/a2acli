# send — Send a Message

Maps to the A2A Protocol's `SendMessage` RPC. Initiates a new task or continues an existing non-terminal task.

## Flags

| Flag | Short | Default | Description |
|---|---|---|---|
| `--stream` | — | false | Opt into the live JSONL event stream (SPEC §11.3). Default blocks and returns a single document — **agents should omit this**. |
| `--wait` / `--sync` | `-w` | false | Deprecated no-op (hidden): blocking is now the default. |
| `--skill` | `-s` | — | Target a specific skill ID on the agent |
| `--out-dir` | `-d` | — | Save artifacts to a directory automatically |
| `--file` | `-f` | — | Save artifact to a specific filename |
| `--instruction-file` | `-i` | — | Path to a file with supplemental instructions |
| `--accept` | — | — | Accepted output MIME types (`SendMessageConfig.AcceptedOutputModes`; repeatable or comma-separated) |
| `--structured-input` | — | — | JSON response (or `@file`) answering a pending `a2aext/structuredinput` schema on an `input-required` task (auto-activates extension via `A2A-Extensions`) |
| `--input-id` | — | — | Request ID for `--structured-input` (auto-detected from `--task` when omitted) |

## Usage

```bash
# Basic: initiate a task and block for the result (default)
a2acli send "Generate a project plan" \
  --service-url http://localhost:9001 --output json

# Target a specific skill
a2acli send "Generate report" --skill reports \
  --service-url http://localhost:9001 --output json

# Continue a multi-turn conversation thread
a2acli send "Add more detail to section 2" \
  --context <ContextID> --service-url http://localhost:9001 --output json

# Continue an active task
a2acli send "Add more detail to section 2" \
  --task <TaskID> --service-url http://localhost:9001 --output json

# Reference a completed task's artifacts
a2acli send "Summarize the previous result" \
  --ref <TaskID> --service-url http://localhost:9001 --output json

# Pass a large instruction file
a2acli send "Fix the bugs" \
  --instruction-file ./instructions.txt \
  --service-url http://localhost:9001 --output json

# Save artifacts to disk
a2acli send "Generate image" \
  --out-dir ./output/ --service-url http://localhost:9001 --output json

# Request specific output MIME types and answer a structured-input prompt
a2acli send "Generate summary" --accept application/json --accept text/markdown \
  --service-url http://localhost:9001 --output json
a2acli send --task <TaskID> --structured-input '{"email":"ada@example.com"}' \
  --service-url http://localhost:9001 --output json

# Piped multi-turn conversation (automatic contextID continuity)
printf "first turn\nsecond turn\n/new\nthird turn\n/exit\n" \
  | a2acli chat --service-url http://localhost:9001 --output json
```

## Output Schema

With `-n` (default blocking), output is a single JSON `Task` object:

```json
{
  "id": "task-abc-123",
  "contextId": "ctx-xyz",
  "status": {
    "state": "TASK_STATE_COMPLETED"
  },
  "artifacts": [
    {
      "name": "result.txt",
      "parts": [{ "text": "..." }]
    }
  ]
}
```

Check `status.state`: `TASK_STATE_COMPLETED` = success, `TASK_STATE_FAILED` = failure. Use `id` in subsequent `get`, `watch`, or `cancel` calls.
