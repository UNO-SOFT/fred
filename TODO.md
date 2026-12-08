# Tasks
First of all, always load the "go" skill.
After successfully ticking a finished task, commit the changes with a nice message.
If possible, note down the price (cost) of the implementation.
As these tasks are mostly independent, /compact before each!

- [x] print the context size and speed (tok/s) after each tool call.
- [x] if a user-sent prompt starts with ! (exclamation mark), then execute the rest of that prompt in the current shell (with the os.Stdin, os.Stdout and os.Stderr).
- [x] remove gate and approval - both from code, tests and documentation!
- [x] history-recall readline-like edit - use https://github.com/chzyer/readline
- [x] add a /compact command for compaction of the current context
- [x] count context length, compact when needed automatically
- [x] implement a lemma-like memory functionality (github.com/xenitV1/lemma)
- [x] copy the core functionality of https://github.com/agnusdei1207/opencode-orchestrator : a commander that owns the task, writes and manages the todo; a planner that creates a detailed plan; and subagents that execute a small part of that plan.
- [x] autorouter: a small model rank the request, how hard is it.
- [x] use worktrees for sessions, leave the merge back to the user (but separate the work).
- [x] TUI: hide (shorten?) the printed commands but give something abotu the thinking process.
