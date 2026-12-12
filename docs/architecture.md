# Hangar Architecture

Hangar is a desktop app for running many coding agents in parallel, each in its own git worktree.

This document describes how Hangar is built today. The reasoning behind major choices lives in the design decision records.

## High-Level Overview

```mermaid

flowchart LR
  subgraph App["Hangar App Process (Go + WebView, Single Instance)"]
    UI["Window UI (React in WebView)"]
    Bridge["Bridge"]
    Notifier["Notifier"]
    Orchestrator["Orchestrator"]
    Supervisor["Supervisor"]
    Workspaces["Workspaces"]
    Store["Store"]
    Runner["Runner"]
  end
  subgraph AgentProcess["Agent Process (One per Chat, Untrusted, Dies with App)"]
    Agent["ACP Agent or Adapter"]
  end
  subgraph Disk["Disk (Outlives every Process)"]
    Files["Worktree Files"]
    Database["SQLite (Event Log + Projections)"]
  end

  Agent == "Edits (No Isolation in MVP)" ==> Files
 
  UI -- "Command (Method Call)" --> Bridge
  Bridge -. "Committed Events" .-> UI
  Bridge -- Command --> Orchestrator
 
  Orchestrator -- Command --> Workspaces
  Orchestrator -- Command --> Supervisor
  Orchestrator -. Event .-> Store
 
  Workspaces -- "Create / Remove Worktree" --> Files
 
  Store -. "Committed Events" .-> Bridge
  Store -. "Committed Events" .-> Notifier
  Store -- "Events + Projections, One Transaction" --> Database
  Database -. "Current State + Replay" .-> Store
 
  Supervisor -. "Signals" .-> Orchestrator
  Supervisor -- "Start, Stop, Prompt, Answer" --> Runner
  Runner -. "Agent Updates as Signals" .-> Supervisor
  Runner <-- "ACP (JSON-RPC over stdio)" --> Agent
 
  style AgentProcess stroke:#d33,stroke-width:2px,stroke-dasharray:5 5
  linkStyle 0 stroke:#d33,stroke-width:3px
  
```

**Reading the diagram:** subgraphs are OS processes, except Disk. Solid arrows are commands, dotted arrows are signals or events. The red arrow crosses the trust boundary: the one place where code Hangar does not control acts on the user's machine.

## Glossary

| Term | Definition |
| --- | --- |
| **Project** | A git repository the user has added to Hangar. |
| **Workspace** | An isolated checkout of a project for one task: its own git worktree and `hangar/*` branch. |
| **Chat** | One conversation with one agent, inside a workspace. |
| **Agent** | The external process that does the coding work (e.g. Claude Code). Untrusted: Hangar cannot see or stop what it does to files. |
| **ACP** | Agent Client Protocol: JSON-RPC over stdio between Hangar and an agent. Some agents speak it natively, others run behind an adapter. |
| **Adapter** | A process that translates an agent's own interface into ACP (e.g. the Claude Agent ACP adapter). From Hangar's side, it *is* the agent. |
| **Approval** | A request from an agent to use a tool. The agent is blocked until the user resolves it. |
| **Command** | A request to change domain state, sent by the UI or by the orchestrator to a component. A command can fail. |
| **Signal** | An uncommitted announcement from a component, like "agent output" or "approval requested". Only the orchestrator receives signals and it turns them into events. |
| **Event** | A fact that has been committed to the log. An event cannot fail since it already happened. |
| **Projection** | A table of current state, updated in the same transaction as the events that change it. Projections are the durable record of current state. |
| **Cursor** | The sequence number of the last event a view has seen, used to resume after a reload. |
| **View** | A consumer of committed events that holds no state of its own: the UI and the Notifier. |
| **UI Message** | A non-durable message from the app to the window, like "focus chat 7". Never persisted so losing one is harmless. |

A project has many workspaces. A workspace has many chats and chats in the same workspace share files and can edit the same ones. The MVP ships one chat per workspace.

## Invariants

These are the rules every change is checked against. If a change needs to break one, update this section and write a decision record first.

### State and Data Flow
 
- **Only the Store touches the database.** Events and projections are always written in one transaction, so they never contradict each other. *Enforced by lint (depguard).*
- **Only the Orchestrator calls other components.** Workspaces, Supervisor, and Store never call each other, and the Runner is used only by the Supervisor. Every cross-component decision lives in one place. *Enforced by lint (depguard).*
- **Views only see committed events.** The UI and Notifier never show something that disappears after a crash.
- **Intent is committed before its side effect runs.** Hangar records what it is about to do (create a worktree, deliver an answer), then does it, then records the result. A crash at any point leaves a record that startup reconciliation can act on.
- **Signals are never dropped.** If the orchestrator falls behind, the Supervisor blocks, which pushes back on the agent. Signals exist nowhere else. Losing one leaves a chat stuck forever.
 
### Lifecycle
 
- **One app per data directory, enforced by an OS file lock held for the app's whole life.** Two instances would write the same state and supervise the same agents.
- **Closing the window never stops an agent. Quitting the app stops every agent.**
- **Agents die with the app, even if it crashes.** Agents run in a job object on Windows and in a process group elsewhere. No agent ever edits files with nothing recording its output.

### Approvals
 
- **An approval is resolved at most once.**
- **An agent never receives a decision that isn't committed.**
- **Pending approvals never outlive the agent that asked.** On startup they are marked expired, and a turn waiting on the user is never auto-resumed.

### Safety
 
- **Hangar only changes what it created: its own worktrees and `hangar/*` branches.** It never edits the user's main checkout, repository config, or agent settings files. Per-tool "always allow" rules live in Hangar's database and are passed to the agent at launch.
- **Hangar never assumes an agent stayed inside its worktree.** In the MVP an agent can access anything the user can. Any code that relies on agent containment is a security bug.
- **Hangar never emulates a permission mode.** It exposes only the modes an agent enforces itself, and never auto-answers approvals to fake one.

## Components

| Component | Responsibilities | Owns | Never |
| --- | --- | --- | --- |
| **Bridge** | Exposes one Go method per command to the UI and pushes committed events and UI messages to the window | The UI boundary | Contains business logic |
| **Notifier** | Turns committed events (e.g. `ApprovalRequested`) into OS notifications and the tray badge | Notifications | Changes state |
| **Orchestrator** | Turns commands and signals into steps across components, records intent and results as events | The order in which things happen | Touches disk, the database, or agent processes directly |
| **Workspaces** | Creates and removes worktrees and `hangar/*` branches, copies configured files into new worktrees | Worktree directories | Modifies the user's main checkout or config |
| **Supervisor** | Starts and stops agents through the Runner, detects exits, and forwards agent updates as signals | The set of running agents | Writes events or decides what a crash means |
| **Runner** | Spawns one agent process and speaks ACP to it: prompts, streamed updates, approval requests, and answers | One agent process | Knows about projects, workspaces, or the database |
| **Store** | Writes events and projections atomically, serves current state and replay from a cursor, and publishes committed events | The SQLite database | Publishes an event before its transaction commits |

### Code Map

| Path | Contents |
| --- | --- |
| `cmd/hangar/main.go` | Entry point: takes the lock, opens the Store, reconciles, starts the window |
| `internal/<component>/` | One Go package per component above |
| `frontend/` | React UI, using bindings generated from the Bridge |

## Key Flows

### App Startup
 
1. Take the OS file lock on the data directory. If another instance holds it, focus that instance's window and exit.
2. Open the Store and run migrations.
3. Reconcile anything interrupted by the last shutdown or crash: workspaces still `creating` are cleaned up and marked failed, workspaces still `removing` finish removal, chats still `running` are marked interrupted, and pending approvals are marked expired.
4. Open the window. The UI loads current state from projections, then subscribes to events from that cursor.
 
### Creating a Workspace
 
1. The UI sends `CreateWorkspace`.
2. The orchestrator records `WorkspaceCreating` (intent first).
3. Workspaces creates the worktree on a new `hangar/<name>` branch and copies configured files.
4. The orchestrator records `WorkspaceReady`, or `WorkspaceFailed` with the error.
 
A crash after step 2 leaves a `creating` row that startup reconciliation cleans up, so no worktree is ever orphaned without a record.
 
### Removing a Workspace

1. The UI sends `RemoveWorkspace`.
2. Workspaces checks the worktree for uncommitted changes. If there are any and the user did not confirm discarding them, the command fails.
3. The orchestrator records `WorkspaceRemoving` (intent first).
4. Pending approvals in the workspace are resolved as cancelled, then the Supervisor stops every agent in the workspace and waits for them to exit.
5. Workspaces removes the worktree. The `hangar/<name>` branch is deleted only if it is fully merged, so committed work is never lost.
6. The orchestrator records `WorkspaceRemoved`, or `WorkspaceRemoveFailed` with the error.

Agents must exit before step 5 because Windows cannot delete files that a running process holds open. A crash after step 3 leaves a `removing` row that startup reconciliation finishes.

### Sending a Message
 
1. The UI sends `SendMessage` to a chat.
2. The orchestrator records the user's message. If the chat has no running agent, it asks the Supervisor to start one, then asks the Supervisor to deliver the message.
3. The Runner sends an ACP prompt. Streamed updates come back as signals and are recorded as events, followed by a `TurnEnded` signal once the turn is over.
 
### Approvals
 
1. The agent sends an ACP permission request and blocks.
2. The Runner forwards it as an `ApprovalRequested` signal through the Supervisor.
3. The orchestrator records `ApprovalRequested` and the `pending_approvals` projection gains a row in the same transaction.
4. The UI shows the request and the Notifier fires an OS notification and updates the tray badge.
5. The user answers. The UI sends `ResolveApproval`.
6. The orchestrator checks the approval is still pending (otherwise the command fails), records `ApprovalResolved`, and only then tells the Supervisor to deliver the answer through the Runner.

If the agent withdraws a request before it is answered, the Runner signals `ApprovalWithdrawn` and the orchestrator removes it from pending.
 
Stopping a chat with a pending approval resolves it as cancelled before the agent is stopped.
 
### Agent Crash
 
1. The agent exits unexpectedly and the Runner reports it to the Supervisor, which sends an `AgentExited` signal.
2. The orchestrator records the exit, expires any pending approvals for that chat, and marks the chat interrupted. The user decides whether to continue.
 
### Window Reload or Reopen
 
The UI holds no state. On load it reads current state through the Bridge, then subscribes to committed events from that point.
 
### Notification Click
 
The Notifier shows and focuses the window, then sends a UI message to open the chat. Nothing is recorded: this is navigation, not a change to domain state.
 
### Quit
 
1. Stop accepting commands.
2. Resolve pending approvals as cancelled, then the Supervisor stops every agent with a deadline.
3. Record the exits, close the Store, release the lock.
 
## Cross-Cutting Concerns
 
### Two Channels to the UI
 
Domain state reaches the UI only as committed events (Store -> Bridge). Window concerns such as focus and navigation travel as UI messages, which are never persisted. Rule of thumb: if the app crashed now, would anyone care this message was lost? If yes, it is an event.
 
### Agent Integration
 
All agents are driven through ACP over stdio, so the Runner implements one protocol. Agents without native ACP support, including Claude Code, run behind an adapter. Each agent kind declares its capabilities (resume, approvals, permission modes) and the orchestrator reads capabilities, never agent names.
 
### Chats and Workspaces
 
The data model is one-to-many from day one, even though the MVP shows one chat per workspace:
 
- Agent processes, messages, events, and approvals are keyed by **chat**, never by workspace.
- Whether a chat may start a turn is decided by a single orchestrator check. In the MVP it always allows the turn. With multiple chats it becomes: at most one chat per workspace runs a turn at a time and messages to other chats wait in a queue.
 
This keeps adding multiple chats per workspace a UI and orchestrator change, with no data migration.
 
### Isolation
 
Workspaces isolate *work*, not *access*. Agents run as the user with the user's full file access. Stronger isolation will plug in behind the Runner without changing other components.
 
### Event Retention
 
Projections are the durable record of current state. The event log is kept for replay to views and for debugging, within a bounded window.
 
### Windows
 
Windows is the first-class platform. Known constraints: long paths (passed per command as `git -c core.longpaths=true`, never written to config), files locked by running processes (stop a workspace's agents before removing its worktree), process trees (job objects), and toast notifications requiring an app identity.
 
### Testing
 
Components are tested against real git repositories and SQLite databases in temporary directories. A fake ACP agent lets the Runner, Supervisor, and approval flows be tested without a real model.
