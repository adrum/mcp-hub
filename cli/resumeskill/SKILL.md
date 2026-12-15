---
name: hub-resume
description: Resume a past session from any agent (Claude Code, Codex or OpenCode) in this conversation. Use when the person runs /hub-resume or $hub-resume, or asks to continue, resume, load or pick up an earlier session, including one from another agent.
---

# Resume a session from any agent

MCP Hub keeps the person's Claude Code, Codex and OpenCode sessions. Its tools
list them and load one into this conversation: `history_list`,
`history_search` and `history_resume` (named with the hub's prefix if your
tools show one). If they aren't there, say that session history is off and
that `hub history enable` (or MCP Hub's Settings) turns it on, then stop.

1. If the person gave a session id, go to step 4 with it.
2. Find sessions in this project: call `history_list` with `folder` set to
   the current working directory and `limit` 15. If the person gave words,
   call `history_search` with them as `query` instead (same `folder`). If
   nothing comes back, try once more without `folder` and say the results
   come from other folders.
3. Show them as a numbered list, newest first, one line each: number, how
   long ago, the agent (Claude Code, Codex or OpenCode), the title, and the
   number of messages. Leave out this conversation itself. Ask which one to
   load, then stop and wait for the answer.
4. Call `history_resume` with the chosen session's id. What it returns is
   that earlier conversation.
5. Say in a few lines where that session left off and what was about to
   happen next, then carry on from there. Don't change any files until the
   person says what to do.
