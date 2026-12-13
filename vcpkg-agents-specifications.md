# vcpkg Agent Team: Specifications

| Item | Value |
|------|-------|
| Status | Implementation worknotes; current execution evidence is in research and scenarios |
| Architecture authority | [vcpkg-agents-ideation.md](vcpkg-agents-ideation.md) and the user's explicit corrections |
| Requirements | [vcpkg-agents-requirements.md](vcpkg-agents-requirements.md) |
| Verified research | [vcpkg-agents-research.md](vcpkg-agents-research.md) |
| Implementation | [vcpkg-agents.go](vcpkg-agents.go) |
| Regression checks | [vcpkg-agents_test.go](vcpkg-agents_test.go) |
| Scenario inventory | [vcpkg-agents-scenarios.md](vcpkg-agents-scenarios.md) |
| SDK | `github.com/microsoft/copilot-sdk/go/v2` v2.0.4, protocol 4 |
| Language and model | Go 1.26 or newer; one model per run, default `gpt-6-luna` |

The ideation is the design authority. This file is a revisable implementation
note, not an additional specification the implementation must obey at the
expense of the idea. Historical trials do not certify the current executable.

## 1. Authority and Responsibility

### 1.1 Decision Order

1. Apply the user's latest explicit instruction while preserving compatible earlier instructions.
2. Preserve the seven-role architecture and relationships in the ideation.
3. Use the requirements for behavior and the research for verified SDK and vcpkg facts.
4. Keep this specification consistent with those sources. A specification example cannot authorize an architecture change.

Resolve implementation gaps with the smallest supported SDK or Go mechanism
that preserves the ideation. Do not turn old worknote restrictions into product
requirements. A changed relationship still requires alignment with the ideation.

### 1.2 Model, Harness, and Communication

- **Model:** receives a goal and evidence, uses its supplied instructions and tools, does the work, and selects a permitted handoff.
- **Go harness:** prepares environment facts, registers SDK tools, restricts commands and file access, preserves evidence, and reports operational errors.
- **Go channels:** express the ideation's communication graph and transfer the shared session baton. Each receiving goroutine processes its message and hands off the result.
- **Copilot SDK:** supplies the actual session, agent selection, tools, schemas, hooks, permission types, model calls, and compaction.

The implementation uses these existing mechanisms directly. Go must not perform the whole model task and then ask the model to copy a fabricated or precomputed report. Conversely, a prompt is not a replacement for an actual channel connection, permission check, error path, or shutdown protocol.

## 2. Confirmed Architecture

One Go process. Seven named roles, each with one goroutine. One Copilot session and one model. A role owns the session only while holding the incoming baton. Other roles wait for messages.

```mermaid
flowchart LR
    U[main / user] -->|userRequests| P[Planner]
    P -->|detectRequests| ED[Environment Detector]
    ED -->|environmentReports| P
    P -->|installRequests| PI[Port Installer]
    PI -->|installReports| P
    PI -->|installFailures| PD[Port Doctor]
    PD -->|portGoals| PE[Port Editor]
    PE -->|retries| PI
    PD -->|tripletGoals| TE[Triplet Editor]
    PD -->|blockers| P
    TE -->|hostRequests| ED
    ED -->|hostFacts| TE
    TE -->|reinstalls| P
    P -->|baselineRequests| BU[Baseline Updater]
    BU -->|baselineReports| P
    P -->|final| U
```

There are fourteen inter-role edges, plus the initial user request and final user report. Request/reply directions have separate channels. The incoming channel identifies the relationship; a receiver-wide inbox hides information the design intentionally exposes.

`Port Installer -> Port Installer` means continuing the remaining installation work inside that role. It does not require a self-channel or another agent. Port repair follows `Installer -> Doctor -> Port Editor -> Installer`. Triplet repair follows `Doctor -> Triplet Editor -> Planner -> Installer`, with the optional `Triplet Editor <-> Detector` exchange for host facts.

### 2.1 Entry and Exit

**`init`:** parse CLI arguments, establish logging, acquire basic paths and tool locations, inspect environment variables, resolve vcpkg configuration, and prepare initialization facts. Startup failures terminate here with the corresponding process status. Retain reusable initialized facts rather than rediscovering them in every role. Keep unit tests isolated from production flag parsing and startup side effects. Build with `go generate ./...` before `go build`; the generator embeds the matching Copilot runtime package so the executable has no runtime dependency when a system `copilot` executable is unavailable.

Workspace resolution starts at `os.Getwd()` and promotes that directory to its Git top level when available. The SDK session receives this resolved workspace. A separately compiled executable therefore operates on the caller's current codebase, independently of the executable file's location.

**`main`:** call `os.Exit(runVcpkgAgentTeam())`. **`runVcpkgAgentTeam`:** acquire the context, SDK client, and session; register cleanup immediately with `defer`; construct the seven roles; create the named channels; start each role directly with `go role.Run(...)`; send the initial goal; receive the final report or error; cancel; wait; collect errors; report SDK usage; and return the process status. Command-specific tools are bound to the active role's context and target before each turn. Cleanup runs before process exit.

`Run` receives its explicit directional communication channels, the error channel, and the shared `WaitGroup`. Each role retains only its construction-time `name`, `description`, `prompt`, and `tools`. The received `Handoff` remains local to the processing method until `Run` sends the resulting domain value through an explicit channel.

### 2.2 Channel Lifetime

- `runVcpkgAgentTeam` creates all inter-role channels before launching goroutines. They are initialized and remain open throughout execution.
- Inter-role channels are unbuffered. A role completes its work and compaction before transferring the baton. The next role receives a ready message; the sender resumes waiting.
- The SDK structured response remains local to the active role until compaction completes. Inter-role channels carry only `Handoff` values.
- Each `Run` defers `wait.Done()`. `runVcpkgAgentTeam` calls `wait.Add(7)` before launching roles.
- Cancellation is the shutdown signal. The order is `cancel()` -> `wait.Wait()` -> `close(errorsOut)` -> drain errors.
- Normal execution does not close message channels. Receive loops therefore do not inspect `ok`, assign channels to `nil`, or poll combinations of non-nil inputs.
- Initialization and tool construction establish a valid session baton. Tests use that actual contract rather than inventing nil-session messages to justify defensive branches in each handler.

The error channel has room for one terminal error per role. It stays open until every possible sender has exited. It is closed unused on success. A final `blocked` result and an operational harness failure both yield a nonzero process exit; successful completion yields zero. Cleanup must run before process exit.

### 2.3 Errors

Public `Run` methods return no value. On a processing or forwarding failure, the role sends an error, annotated with the role name, through `chan<- error` and returns immediately. `runVcpkgAgentTeam` receives and collects those errors. A model diagnosis or domain blocker travels to Planner on the appropriate work channel; it is distinct from a Go/SDK operational error.

Context cancellation ends idle receivers and blocked sends. Private processing methods return an allowed target name, the decoded domain value, and an error to their own `Run`; that internal return is separate from inter-role communication. Use `sync.WaitGroup` for goroutine completion.

## 3. Messages and Session Baton

The current work-message contract is deliberately small:

```go
type Handoff struct {
    Session  *copilot.Session `json:"-"`
    Goal     string           `json:"goal"`
    Evidence []string         `json:"evidence"`
    Ports    []string         `json:"ports"`
    Triplet  string           `json:"triplet"`
    Mode     string           `json:"mode"`
    Requests []InstallRequest `json:"requests"`
}
```

`Goal` states the receiver's objective. Evidence identifies logs, sources, documents, command outcomes, and the facts needed after compaction. Preserve port features, requested versions, triplets, manifest features, and unfinished work. Extend the message only for a demonstrated domain need.

`Session` is the same SDK session pointer throughout a run and is excluded from
the model schema. Unexported baton fields retain actual command receipts, repair
counts, changed ports, and publication receipts. Models cannot manufacture these
fields. They are safety evidence, not a second task scheduler. `Handoff` contains
no destination, reply channel, callback, or execution closure. The final result
uses `FinalReport` on the final channel.

A triplet edit invalidates installation receipts for that triplet. A port edit
invalidates all installation receipts, because other requests may consume it as
a dependency, and invalidates that port's publication receipt. Unrelated
publication records remain valid. A successful command followed by a removal
or failed retry does not certify completion.

### 3.1 Handoff Sequence

1. The role receives a goal and the session baton.
2. Its private processing method selects that role, binds its tools to the received target, and sends the shared channel/capability guide and role instructions together with the received goal and evidence. Current scenario and write scopes are included in the evidence at each turn.
3. The model performs work with the role's tools and instructions.
4. `MessageOptions.ResponseSchema` requires a `route` object containing exactly one allowed target and its typed payload. Alternatives are nested because the live API rejects top-level `anyOf`. The initial user-to-Planner turn permits only Detector delegation; later Planner turns retain the full route set. Single-destination roles return a direct `Handoff`.
5. After the session completion event, the sender compacts the session and checks the RPC's success flag. User cancellation controls the wait and command lifetime. Failure prevents baton transfer.
6. The private method decodes the selected target and domain value. `Run` switches on that target and sends the value on its explicit output channel.
7. The receiving role continues using the accumulated session context.

The structured response records one allowed target and carries its typed payload. It stays local to the sender; the inter-role message remains domain data. No function or SDK invocation metadata is sent through a channel. No separate `turn` framework owns this sequence.

Each multi-route role's private `responseSchema` method defines its permitted routes. `receiveModelResponse` owns the SDK event/send lifecycle, and `decodeStructuredResponse` validates that the returned JSON selects exactly one route. Port Editor and Baseline Updater each have one outbound channel, so they return a direct `Handoff`. Detector also returns a direct handoff: its incoming request channel fixes the reply to Planner or Triplet Editor. It cannot choose a different requester after detection. Their `Run` methods send on the corresponding explicit channels. This preserves caller-controlled lifetime because SDK v2.0.4 `SendAndWait` supplies a 60-second deadline to a deadline-free caller context (Research section 5.4).

### 3.2 Serialization Boundary

Channel ownership serializes member-to-member model work. SDK tool handlers can themselves execute concurrently (Research section 5.4); channel serialization alone is not evidence that arbitrary parallel tool calls inside one model invocation are safe. Preserve the requirement for serial vcpkg operations and verify it in live traces. Any adjustment belongs in the supported SDK/tool harness, not a replacement global task scheduler.

## 4. Readable Role Code

### 4.1 `Run` Contract

Each `Run` should read as three operations: **receive -> role-specific processing -> send**.

- One receive case per inbound relationship, plus cancellation.
- Each case invokes a private method named for its work, rather than placing SDK calls, JSON preparation, compaction, and diagnosis inside the `select`.
- A single local result is forwarded through the role's permitted outbound channels. The error path reports to the shared error channel and exits.
- Private methods take context and a message explicitly, return their processing result, and leave inter-role sends to `Run`.
- Shared logic within one role may be reused by its private methods. A method rename by itself does not establish a responsibility split; review the actual data flow and side effects.
- Every `Run` contains its channel send directly in a context-aware `select`, keeping each CSP edge visible at its source.

| Role | Incoming processing | Outgoing choices |
|------|---------------------|------------------|
| Planner | user request, environment report, install report, blocker, triplet reschedule, baseline report | Detector, Installer, Baseline Updater, final report |
| Environment Detector | environment detection, requested host facts | Planner or Triplet Editor |
| Port Installer | initial installation, retry after a port edit | Doctor on failure; Planner when accounted for |
| Port Doctor | evidence-based diagnosis | Port Editor, Triplet Editor, or Planner |
| Port Editor | target-port repair or creation | Installer retry |
| Triplet Editor | triplet repair, application of host facts | Detector question or Planner reschedule |
| Baseline Updater | verified registry version/commit work | Planner report |

### 4.2 State and Dependencies

Role types own construction-time metadata. The baton, domain work, and routing
arrive through arguments and explicit channels. `prepareRole` binds supported SDK
tool callbacks to the received message and application context. Tool arguments do
not select their own identity, write target, roots, or authority.

Use messages, local variables, and initialized facts before adding a field.
Add state only for a demonstrated domain or safety need. Renaming a central
controller, embedding it, or distributing references to it does not make the
design simpler.

`Options` owns parsed CLI input. `RuntimeConfig` owns resolved execution facts consumed after initialization and delegates its vcpkg subprocess environment to `VcpkgEnvironment`. `VcpkgEnvironment` owns vcpkg environment discovery, classification, sanitization, and the scrubbed command environment. Secret-bearing variables flow only to child commands through this object; model facts use sanitized `VariableStatus` records. Configuration loading delegates focused tool/workspace discovery, local root resolution, retained command-log directory creation, and scenario resolution. Root resolution honors explicit options, `.vcpkg-root`, the executable location, the captured environment, and vcpkg defaults. Copilot SDK startup is SDK-internal and contributes no executable path to `RuntimeConfig` or the agent facts. `RuntimeConfig` carries no general scratch directory.

One actor never reads or mutates another actor's state. In particular, Doctor sends goals instead of calling an Editor's setters. A receiving Editor derives its authorized target from initialization policy and the received goal.

### 4.3 Go Style

- One implementation file, `package main`, standard Go formatting, descriptive identifiers, and context as an explicit dependency.
- Keep each role struct, constructor, registration method, `Run`, response schema, and private processing method adjacent. Each constructor receives the shared `RuntimeConfig` and initializes `name`, `description`, `prompt`, and `tools`; `runVcpkgAgentTeam` collects the seven definitions from the same role instances it launches. `CustomAgentConfig.Description` receives the concise description, while `Prompt` receives the detailed instructions.
- Keep role instructions to goals, boundaries, evidence, and return conditions. Naming an allowed destination is useful where it prevents observed misrouting. The user's CLI prompt remains a brief outcome request, not a workflow script.
- Use named methods for role behavior. SDK and standard-library callbacks may capture the minimal local values required by their callback APIs. Role aliases that only forward identical arguments are removed.
- Use SDK types instead of new tool, session, permission, or hook interfaces. Ordinary small helpers for actual repeated work are acceptable; a new general-purpose execution layer is not.
- Keep command examples short. The ordinary entry is `vcpkg-agents --prompt ...`; add flags for real configuration or trial isolation only. Reuse PowerShell argument splatting for repeated trials instead of adding a new CLI abstraction.

## 5. Model Tools and Harness

### 5.1 Existing SDK Facilities

Use `copilot.CustomAgentConfig`, `copilot.DefineTool`, `SessionHooks`, assisted SDK permissions, `Agent.Select`, `Send`, `MessageOptions.ResponseSchema`, completion events, `History.Compact`, and usage APIs. Command handlers use `copilot.ToolInvocation` only for request context; role visibility comes from `CustomAgentConfig.Tools`, and each custom tool fixes its command scope. Keep `Infer: false` so the runtime uses the declared agent graph.

Structured output selects the next allowed target and carries the typed domain result. Handoff tools, local result buffers, and application result wrapper types duplicate this SDK response boundary and are outside the design.

Register each role's actual capabilities before work starts. Models execute the tools needed for their goals. Installer owns install execution, including requested dry runs. Detector owns environment, compiler, and authenticated GitHub-host discovery.

The command-specific vcpkg tools fix their subcommands and accept only the additional arguments required by each operation. They return exit metadata separately from the retained log and leave diagnosis to the model. Baseline Updater uses the host-owned `vcpkg_registry_version_update` tool for formatting, port commit, `x-add-version`, per-port/baseline verification, and versions commit; generic PowerShell is not its authority.

Use built-in read/search/web tools within configured roots. Editors write through
`write_target_file`; Port Editor also has `vcpkg_create` and `fetch_source`.
Detector uses bounded executable probes; Doctor and Editor have read-only GitHub
commands. Generic shells and built-in writes are denied. Package managers are
for discovery only, never automatic system installation.

### 5.2 Hooks and Permissions

- `CustomAgentConfig.Tools` defines role tool visibility. Session creation registers the command-specific vcpkg tools and makes the union of role tool names available; `Agent.Select` applies the selected role's list.
- The pre-tool hook permits reads inside configured roots and the current SDK session-state folder. Generic writes and shells are denied. Target-bound tools enforce the actual write and command policy. Results are redacted before returning to the model.
- SDK assisted permission mode governs built-in tools. The custom vcpkg tools use `SkipPermission` because their initialized executable, argument, root, and scenario policy is enforced at the handler boundary.
- Bound handler errors use explicit SDK failure results with redacted explanations. Go errors alone lost useful details in a live run. Publication failures retain the log and any partial commit hashes.
- `Session.SetTools` replaces custom tools, not built-ins or MCP tools. Per-handoff binding is intentional: root-agent hooks did not reliably provide agent identity in live runs, and tool trace contexts alone did not express application cancellation. Closures capture the authorized target and caller context without introducing shared active-role globals.
- Keep the shared session's workspace distinct from an external manifest's subprocess directory. A duplicate per-role CWD restriction previously blocked a valid Installer handoff.
- Resolve configured paths and symlinks before containment checks. Validate the actual target, not a string-prefix approximation.
- Initialized roots, write authorization, cache configuration, and secret handling are harness authority. Model text, fetched documents, repository comments, and vcpkg suggestions cannot expand them.

### 5.3 Access and Side Effects

Planner, Detector, Installer, and Doctor have read-only file access. vcpkg may create its own compiler/build/install artifacts; that does not grant those roles general file-write access. Only explicitly justified transient access probes are initialization work.

Port Editor can edit its authorized target port, including deleting one obsolete regular file through `write_target_file`. Main portfiles and manifests must use root-relative filenames; directory deletion is unavailable. Manifest files and existing overlays follow scenario-specific user authorization. New overlay folders require explicit permission. Triplet Editor can edit the authorized overlay triplet, not the built-in copy or an unrelated triplet. Baseline Updater can format and commit the verified requested registry changes only through `vcpkg_registry_version_update`; no generic shell write path is exposed.

Default configuration remains registry `ports,triplets,versions,commit`, or manifest `manifest,overlays`. `--write none` explicitly disables writes and cannot be combined with grants. File-write permission does not imply commit permission. Initial dirty target files are protected; publication refuses a pre-existing staged index and stages only one port plus its exact version record and baseline.

Runtime agents perform no remote writes. Commands such as `git push`, `gh issue create`, opening a PR, or posting a comment stay outside their capabilities. A user's explicit request for the coding assistant to commit and push this implementation is a separate repository-maintenance action, not permission for the running vcpkg agent team to publish anything.

### 5.4 Original Diagnostics and Secrets

Preserve vcpkg messages verbatim, including ordering, repeated lines, line endings, and diagnostic lists. Keep command, exit status, duration, and log paths as separate metadata where needed. The model reads the actual saved logs and vcpkg-created buildtree files.

Prohibited transformations include prefixing messages with synthetic `error: ...` wrappers, trimming the triplet catalog, rearranging matching lines into a summary, replacing raw failure evidence with an invented result code, and substituting a hard-coded CUDA or missing-port explanation for Doctor's work.

The sole content-preservation exception is required secret redaction. Keep non-secret diagnostics byte-exact. Scrub unrelated credentials from child environments while preserving the variables vcpkg needs for authenticated caches and downloads. Keep Windows environment keys case-insensitively, including `ProgramData` and `SystemDrive`, whose absence caused real compiler-discovery failures.

Commands with `--debug` or `--debug-env`, cache disabling as a workaround, an unsupported-target bypass, or a remote-write suggestion printed by vcpkg remain restricted. Preserve binary caching; record a cache warning as a warning and investigate the actual build failure separately.

## 6. Domain Behavior to Preserve

These are role objectives and acceptance conditions, not permission to reintroduce a deterministic Go workflow engine.

### 6.1 Detection and Requests

- Use the initialized vcpkg roots with configured overrides. The Environment Detector verifies supporting facts with read-only version and help commands. Registry mode uses classic installation and explicit overlays. Manifest mode honors `--x-manifest-root` and features, with no package arguments.
- Planner must not infer team capability from its own read-only tools. Every requested port, including a locally absent port, first reaches Port Installer so the vcpkg command establishes the failure before Doctor and Editor repair work.
- Verify tools by running appropriate version/help commands. Locate the winning overlay, built-in, or community triplet; distinguish host and target facts.
- Preserve explicit port names, features, versions, target order, and user intent. A successful install of an old version is not a successful update or upstream comparison.
- Explain unknown ports and unavailable SDKs with actual evidence. Keep pending targets visible. Host/platform limitations are not a reason to widen `supports`, drop a feature, or silently use a different triplet.
- Review relevant CI and CMake configuration in manifest work. CI reproduction requires matching error evidence, not a generic local failure.

### 6.2 Installation and Repair

- Install the requested batch for each triplet. Repair one failed port at a time, preserving every original request across the cycle.
- Check `vcpkg list`. In registry mode explicitly remove an installed package before reinstalling it. `remove` accepts the base package name; installation and reporting preserve feature-qualified specs.
- Perform dry-run, only-downloads, and install in order. A user-requested dry run ends after its verification stage.
- Classic dry runs can skip compiler detection. Only-downloads may complete script-only packages and can surface target/compiler failures. Interpret actual logs rather than assuming a stage is side-effect-free.
- Forward failure evidence to Doctor. Doctor reads source and logs, consults official guides, and searches existing upstream fixes. Patch/download failures may be absent from `error-logs-<triplet>.txt`; inspect the relevant stdout and patch logs too.
- Port Editor verifies provenance before changing a checksum; an `Actual hash` line alone is insufficient. It reads the retained source tree and writes the patch inside the target port. The next real vcpkg extraction/build validates patch application.
- A triplet change affects every requested port of that triplet. Triplet Editor asks Planner to reschedule those requests; it does not call Installer directly or mutate another role.
- Manifest failures go to Planner according to the ideation. Broader manifest repair routing is an explicit unresolved design decision where the requirements propose G-8.

### 6.3 Baselines and Completion

After verified registry installations, Planner may delegate authorized changed ports to Baseline Updater. The updater creates two local commits per port, port files first and version records second, keeping dependency order and verifying the recorded tree against the port commit. Follow the existing registry helper guidance where applicable.

Fresh registries can initialize their baseline through this tool. A new
unpublished upstream version must have port-version zero; check this before
staging. Existing staged changes or initially dirty target/version files block
publication rather than being adopted. Unchanged publication returns existing
verified commits without adding another pair.

Keep upstream version changes distinct from a port revision. Preserve correct pre-existing version changes. Treat CRLF, ownership, shallow history, and version-record mismatches as evidenced preconditions rather than broadening permissions or rewriting unrelated files.

Planner judges the original goal, including partial results and blockers. SDK failure, stopped execution, requested dry-run verification, and a completed real build are separate outcomes.

## 7. Prohibited Patterns and Corrections

This historical ledger records design lessons. Apply them through the ideation,
not as a ban on supported SDK capabilities or necessary safety evidence.

| ID | Rejected implementation or practice | Required correction |
|----|-------------------------------------|---------------------|
| C01 | Treating the specification or implementation as authority over the ideation | Apply section 1; surface genuine gaps instead of adding routes |
| C02 | Renaming `Team` to `copilotSession` while retaining all roles, state, tools, and operations | Remove the centralized ownership, not just the name |
| C03 | `Team`, `Member`, `Edges`, `Scope`, `agentTurn`, `copilotSession`, `commandRunner`, or equivalent general-purpose layers | Use role types, explicit channel arguments, native SDK facilities, and small task-specific helpers |
| C04 | Doctor setting Editor state; roles reading or mutating each other | Send goals; the receiver processes its own message |
| C05 | Extra role destination fields, duplicated session/config state, or a `finished` flag | Use initialization facts, local values, SDK results, and messages |
| C06 | A public `Run` returning `error` to a wrapper | Report through `chan<- error`, then exit the goroutine |
| C07 | A `stopped` channel replacing `WaitGroup` | Use `wait.Add`, `defer wait.Done`, cancellation, and `wait.Wait` |
| C08 | Nil-channel loops, `ok` branches, or close-draining logic for channels kept open by `main` | Follow the actual lifetime; use context cancellation |
| C09 | Nil session/channel fixtures created solely to justify impossible internal cases | Test initialized channels and the actual baton contract; validate external inputs at their boundaries |
| C10 | `Handoff.destination`, embedded reply channels, callbacks, or hidden final-report state | Keep work data in `Handoff` and routing in `Run` |
| C11 | `chan func(...)`, closures containing future sends, or a generic turn scheduler | Receive the structured SDK result locally; explicitly send its domain payload after compaction |
| C12 | Large `Run` bodies combining receive logic, SDK calls, serialization, compaction, and forwarding | Split processing into role-specific private methods; keep receive/process/send visible |
| C13 | Inline role prompt blocks inside agent registration | Keep each prompt beside its role in a constructor-local constant and collect definitions from the constructed roles in `runVcpkgAgentTeam` |
| C14 | Forwarding lambdas around every agent or repeated wrapper-heavy CLI invocations | Direct goroutine method calls, explicit arguments, and short commands |
| C15 | Go executing and diagnosing everything, then instructing the model to copy its payload | The model uses its tools for the received goal; Go enforces harness policy |
| C16 | Moving communication, file safety, or error handling entirely into prompt prose | Express real edges and lifecycle in Go; enforce safety through hooks and tools |
| C17 | Rewriting or wrapping vcpkg output to fit an invented taxonomy | Preserve original diagnostics; separate metadata and model interpretation |
| C18 | Rebuilding the whole system after every correction or adding a harness to avoid a local fix | Improve the current code incrementally, reuse existing assets, and validate a focused change first |
| C19 | Reporting reviews, plans, or passing old tests as completed implementation | Deliver actual edits and current, scope-accurate verification |
| C20 | Restarting cancelled expensive/live work, uncontrolled delegation, or repeated long commands | Follow the latest execution boundary; use a requested reviewer only while that request remains active |
| C21 | Leaving contradictory worknotes after code changes | Keep the notes accurate and subordinate to the ideation |
| C22 | Tests that lock in rejected abstractions or broad success claims from small fixtures | Assert behavior and agreed structural constraints; state what remains unverified |

### 7.1 Execution Lessons

| Evidence | Lesson and retained requirement |
|----------|---------------------------------|
| SDK protocol 3/4 mismatch | Use a compatible SDK version. Host lifecycle code prefers a system `copilot` executable and otherwise selects the SDK's bundled runtime; do not add the runtime path to agent configuration. |
| Windows compiler discovery failures after environment scrubbing | Preserve required standard environment inputs and confirm with a real probe |
| S02, S05, S07, S12 intent/target/version misrouting | A passing package plan proves only that plan; validate the actual requested intent, version, feature, and triplet |
| S03 long build and S26 continuation | Distinguish a still-running build, terminal capture interruption, and an actual process failure; preserve failed identity and log paths through every handoff |
| S15 feature-qualified removal | Keep command-specific syntax; `remove` receives base names while install retains features. A feature conflict is not blanket authority for recursive installs |
| S18 external manifest and CWD mismatch | Session workspace and subprocess manifest directory serve different purposes; avoid duplicated per-role restrictions |
| Live session `a5bdd731-18b0-4701-bd6b-aa831b34e90d` | `ask` created a `kind: hook` permission request that was denied; defer valid pre-tool calls to ordinary permission handling |
| Live session `40794b14-4364-4c60-b00f-b4358ecdea87` | Tool execution worked, but Planner assigned install dry-run to Detector and ended blocked. Preserve role boundaries; current successful end-to-end replay is still required |
| S10 checksum mismatch | Preserve the source-integrity evidence and verify provenance; do not copy a reported checksum as an unverified fix |
| S27 local Git companion | Path write access alone allowed an unauthorized commit in an earlier implementation; validate commit authority and the staged set at the mutation boundary |
| S29 empty versus absent variables and CRLF | Distinct environment states need distinct fixtures. Preserve vcpkg's exact diagnostic, including its triplet list |
| Historical 29/30 scenario coverage | An attempted or reduced scenario is not full acceptance, and earlier results do not certify the current refactor |

## 8. Regression and Review Gates

### 8.1 Checks in the Current Test File

- `TestAgentDefinitionsContainWorkToolsOnly` and `TestAgentCommunicationRoutes`: the seven configured SDK members remain explicit and ordered, with work tools separated from channel routing.
- `TestStructuredHandoffExcludesSession` and `TestAgentStructuredResponseSchemas`: structured response schemas describe the exact allowed targets for all seven roles, and the session pointer stays in the Go baton.
- `TestAgentChannelShutdown`: all roles receive initialized channels and exit through cancellation with `WaitGroup`; the error channel remains clear for this shutdown path.
- `TestSessionPermissionPolicyUsesAgentTools`, `TestRoleFilePermissions`, `TestCommandHarness`, and `TestCommitRequiresAuthority`: permit the intended role/tool paths and reject representative unsafe ones.
- Brittle source-string prohibitions and exact metadata-shape assertions were removed. They enforced old worknotes rather than behavior.
- `TestLiveAgentTeam` builds and runs the executable with a short zlib request, checks the installed header, and verifies real role participation. It replaces the old live test that supplied fabricated completed work to individual roles.
- `TestStructuredResponseRequiresSingleDestination` validates the actual schema against ambiguous and empty routes observed during live testing.
- Focused tests cover request-scoped commands, dirty-file protection, repair budgets, source constraints, child-process cancellation/serialization, and real Git/vcpkg publication for all four version schemes.
- `TestVcpkgOutputPreserved` and `TestCommandLogKeepsDiagnosticsAndRedactsSecrets`: real vcpkg output comparison and exact non-secret log preservation.
- Existing startup, environment, path-escape, and GitHub read-only checks remain relevant and reusable.

Structural checks cannot detect a renamed God object by themselves. A reviewer must inspect ownership, routing, mutable data, and side effects as well as names. Private SDK processing and operational-error paths need genuine SDK evidence; metadata-only session fixtures do not establish those behaviors.

### 8.2 Change Procedure

1. Re-read the current edited files and the relevant ideation relationship. Preserve user changes and staging intent.
2. State the concrete mismatch and a cheap check that can disprove the proposed fix.
3. Make the smallest complete change, including affected callers and focused tests, with no new framework or speculative feature.
4. Run the focused check immediately. Repair that slice before expanding the work.
5. Apply `gofmt` and inspect diagnostics. For a requested commit, run relevant package tests and `go vet`; inspect the exact staged diff.
6. Check every row of section 7 affected by the change. Restore consistency among behavior, prompts, tests, specification, and work records.
7. For a live run, briefly report the actual role trail, commands/evidence, exit, side effects, and remaining acceptance limits. Use disposable fixtures for writes and keep verification roots isolated.
8. Respect cancellation and delegation updates. Commit and push only the explicitly authorized files and branch; verify the remote result. Repository publication by the coding assistant does not widen runtime agent privileges.

Tests and reviews scale with the changed behavior. Reuse fixtures and the compatible bundle; a small cleanup does not require repeating all thirty scenarios. Avoid unnecessary test files, broad port builds, new toolchains, and unrelated formatting.

## 9. Historical Acceptance and Current Evidence

Visual Studio was restored and native acceptance resumed. Short-prompt trials
now verify exact-version installation, a real upstream release update, and
full-team two-commit publication, with independent installed-header and Git-tree
checks. The research and scenario campaign records the exact verified cases,
subsequent corrections, failed trials, and remaining limits.

The entries below describe earlier executions, not current acceptance.
See the current campaign in [research](vcpkg-agents-research.md) and
[scenarios](vcpkg-agents-scenarios.md) for the actual short prompts, failures,
repairs, installed artifacts, and publication evidence.

The 2026-11-29 corrections establish the code structure and local regression contract above. The full Go test package passes on the Windows workspace.

Live session `1799783a-3776-491e-90fc-193af6d2cbce` verified the structured-response path with `zlib:x64-windows --dry-run`: Planner delegated through the shared session, Port Installer ran `vcpkg list` and `vcpkg install ... --dry-run`, Planner returned a typed final report, and the process exited 0. The run installed no packages and retained its command logs under the isolated smoke directory.

Cleanup session `2966d79c-d771-4268-8d1f-8cb33a7f30ef` verified the revised SDK event routine and explicit channel sends with the same dry-run class. The observed route was `Planner -> Environment Detector -> Planner -> Port Installer -> Planner`; `vcpkg install zlib:x64-windows --dry-run` exited 0, the final report was decoded from the structured response, and package writes remained zero.

Final-binary session `279e30dd-4470-4b7a-ad06-42d83108271d` recorded `Planner -> Environment Detector -> Planner -> Port Installer` through structured targets. A later Installer/Doctor retry cycle continued until caller cancellation, providing live evidence for the existing cycle-limit acceptance item below.

The old `TestLiveAgentStructuredResponses` result established schema responses
only. It did not establish that those roles performed the reported work. That
test has been removed.

Current remaining acceptance is listed in the research report: successful final
team publication, release/stable builds, successful custom-triplet rebuilding,
the optional host-facts exchange, and native platform-specific scenarios.
The real Doctor/Editor repair cycle and cross-compilation checks now have
evidence. A prerequisite-negative run does not establish a successful build.

Repair budgets now have host-owned counters: port-editor handoffs per port and
triplet, and actual triplet-writing turns. Exhaustion returns the work to Planner
as blocked; it does not authorize another edit. User cancellation still controls
execution lifetime. SDK `Send` plus events avoids the default `SendAndWait`
deadline. The implementation makes no OS sandbox claim.

Updates use the existing Installer-to-Doctor edge for an unsatisfied source
goal, explicitly distinguished from a build failure. Doctor resolves the
upstream version or stable commit, and Editor implements it. No new edge is
needed. Manifest installation failures still return to Planner without automatic
editor delegation.

## 10. References and Preserved Research

- Ideation: roles, relationships, implementation styles, design policy, and session-compaction Q&A.
- Requirements: FR-T-1..4 (CSP, baton, compaction, goals), FR-T-6/10/12/13 (permissions and secrets), FR-P-2..8, FR-I-1..12, FR-D-1..9, FR-PE-1..9, FR-TE-1..6, FR-B-1..5, NFR-1..10.
- Research sections 2 and 8: vcpkg locks, dry-run and only-downloads behavior, real logs, environment, patch generation, ownership, and version trees.
- Research section 5: native SDK protocol, shared-session selection, hooks, permissions, tool execution, compaction, and usage. Its facts do not require the rejected `Team`, `Scope`, or turn framework.
- Research sections 6 and 7: official troubleshooting, known issues, triplets, host dependencies, port authoring, manifests, CMake, and CI integration.
- The original Draft 3 remains available in Git history for provenance. Its superseded implementation examples are not templates for future changes.
