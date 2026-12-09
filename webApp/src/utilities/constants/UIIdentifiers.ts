/**
 * Centralized UI test identifiers (data-testid). No magic strings in components
 * or tests — reference these. The future black-box uitests Playwright package
 * selects interactive elements by these stable ids.
 */
export const UI_IDENTIFIERS = {
  Shell: {
    APP_BAR: 'app-bar',
    APP_SHELL: 'app-shell',
    BRAND: 'app-shell-brand',
    PROJECT_MENU: 'project-menu',
    projectMenuItem: (projectId: string) => `project-menu-item-${projectId}`,
    PROJECT_MENU_NEW: 'project-menu-new',
    ACCOUNT_MENU_BUTTON: 'account-menu-button',
    ACCOUNT_MENU_HOME: 'account-menu-home',
    ACCOUNT_MENU_ALL_PROJECTS: 'account-menu-all-projects',
    ACCOUNT_MENU_CHANGES: 'account-menu-changes',
    ACCOUNT_MENU_BILLING: 'account-menu-billing',
    ACCOUNT_MENU_TEAM: 'account-menu-team',
    TEAM_NAV: 'team-nav',
    USER_LABEL: 'user-label',
    LOGOUT_BUTTON: 'logout-button',
    DEV_MODE_BADGE: 'dev-mode-badge',
    THEME_SWITCHER: 'theme-switcher',
    themeOption: (key: string) => `theme-option-${key}`,
  },
  ProjectsLanding: {
    SCREEN: 'projects-landing-screen',
    GRID: 'projects-grid',
    EMPTY_STATE: 'empty-state',
    NEW_PROJECT_CARD: 'new-project-card',
    NEW_PROJECT_BUTTON: 'new-project-button',
    CREATE_PROJECT_DIALOG: 'create-project-dialog',
    NEW_PROJECT_NAME_INPUT: 'new-project-name-input',
    CREATE_PROJECT_SUBMIT: 'create-project-submit',
    CREATE_PROJECT_CANCEL: 'create-project-cancel',
    CREATE_PROJECT_PREREQS: 'create-project-prereqs',
    // The operating-model choice (selfOperated | archistratorOperated) in the create
    // dialog: the fieldset, and one radio per model keyed by its wire value.
    OPERATING_MODEL: 'create-project-operating-model',
    operatingModelOption: (model: string) => `operating-model-${model}`,
    projectCard: (projectId: string) => `project-card-${projectId}`,
  },
  HomeBase: {
    SCREEN: 'home-base-screen',
    ECONOMICS_STRIP: 'economics-strip',
    ARTIFACT_TOC: 'artifact-toc',
    ARTIFACT_PROSE: 'artifact-prose',
    tocRow: (kind: string) => `toc-row-${kind}`,
    // The ONE card that replaced the three phase cards (stage 5 §7.4): the plan
    // is the project's one working surface now, so home base offers one door.
    OPEN_PLAN: 'home-base-open-plan',
    // Ghost-project recovery affordance (repo adopted but head-state init failed).
    GHOST_PANEL: 'home-base-ghost-panel',
    GHOST_FINISH_SETUP: 'home-base-ghost-finish-setup',
    GHOST_BACK: 'home-base-ghost-back',
    // Review-policy preset control (vibes / checkpoints / full) + its permanent
    // deploy/spend/schema risk-floor note.
    REVIEW_POLICY: 'review-policy-control',
    reviewPolicyOption: (preset: string) => `review-policy-option-${preset}`,
    REVIEW_POLICY_FLOOR_NOTE: 'review-policy-floor-note',
    // The door to the project's state history (use case view-the-project-state-log).
    OPEN_STATE_HISTORY: 'home-base-open-state-history',
  },
  // The `DesignWizard` namespace (SCREEN, artifactStep) went with the design
  // wizard itself — the slim spine under `DesignExperience` is the only stepper
  // over the Phase-1 artifacts now.
  UseCaseCarousel: {
    // The renderer's own root. It says "UseCaseCarousel MOUNTED" and nothing
    // more — the classification → renderer seam is what a black-box case needs
    // to assert now that the Activity Experience is the only surface that
    // reaches these views (stage 5, Task 14). Carried on the populated root
    // AND on the drafted-nothing-yet branch, so the id means the renderer ran,
    // not that the artifact had content.
    ROOT: 'usecase-carousel',
    // The Core Use Cases artifact's grouped use-case picker (Core / Variations
    // ListSubheader sections — A6). Selectable black-box via testid rather than
    // its "Use case" label text.
    PICKER: 'usecase-picker',
    // View-mode toggle (walkthrough choose-your-path vs. full activity diagram).
    VIEW_WALKTHROUGH: 'usecase-view-walkthrough',
    VIEW_DIAGRAM: 'usecase-view-diagram',
    // Ch. 4 band-context marker on the corpus summary line ("target 2–6") —
    // carries the warning accent when the core count falls outside the band.
    CORE_BAND: 'usecase-core-band',
    // The WHY-core essence rationale prose on a CORE use case's sidebar card
    // (symmetric to the nonCore rejectionReason).
    ESSENCE_RATIONALE: 'usecase-essence-rationale',
    // Per-use-case navigable join → the Architecture step's Dynamic lens,
    // preselected to this use case's call chain (?view=<dynamic-view-key>).
    CALL_CHAIN_LINK: 'usecase-call-chain-link',
    // The walkthrough's "Next" advance control (single-successor step). Black-box
    // hook for asserting the per-step camera move on the you-are-here map.
    WALKTHROUGH_NEXT: 'walkthrough-next',
    // Walkthrough nav: rewind one step / restart from the start node.
    WALKTHROUGH_BACK: 'walkthrough-back',
    WALKTHROUGH_RESTART: 'walkthrough-restart',
    // A branch-choice button at a decision/fork, keyed by its outgoing edge
    // (`${from}-${to}` — the same edge key the activity diagram uses).
    walkthroughBranch: (edgeId: string) => `walkthrough-branch-${edgeId}`,
    // A breadcrumb Path chip, keyed by its position in the walked path.
    walkthroughPathStep: (index: number) => `walkthrough-path-${String(index)}`,
    // The you-are-here map's CURRENT step node (the ringed node). Exactly one is
    // present in walkthrough mode; its identity changes as the reader advances.
    WALKTHROUGH_CURRENT_NODE: 'walkthrough-current-node',
    // Per-use-case realization roll-up chip ("N/M steps realized"), rendered next
    // to the CORE/NON-CORE chip — the carousel-level summary of the walkthrough's
    // per-step badges (Task 11).
    REALIZATION_CHIP: 'usecase-realization-chip',
    // The current walkthrough step's realization badge on the focus card — one of
    // "✓ realized" / "✗ <ruleId>" / "— no realization".
    STEP_BADGE: 'usecase-step-badge',
    // The current step's compact mono call list + "View call chain" join, shown
    // below the focus card's title whenever the step is realized.
    STEP_CALLS: 'usecase-step-calls',
  },
  DesignExperience: {
    ROOT: 'design-experience',
    CLOSE: 'design-close',
    SLIM_SPINE: 'slim-spine',
    LOADING_SKELETON: 'design-loading-skeleton',
    spineStep: (kind: string) => `spine-step-${kind}`,
    REQUEST_DRAFT: 'request-draft',
    RESEARCH_INPUT: 'research-input',
    RESEARCH_INPUT_TITLE: 'research-input-title',
    RESEARCH_INPUT_TEXT: 'research-input-text',
    RESEARCH_INPUT_SUBMIT: 'research-input-submit',
    GENERATING_SCENE: 'generating-scene',
    GENERATING_ROLE_LINE: 'generating-role-line',
    AMENDING_NOTICE: 'generating-amending-notice',
    CI_JOB_NOTICE: 'ci-job-notice',
    CI_JOB_LINK: 'ci-job-link',
    ARTIFACT_INTRO: 'artifact-intro',
    // Header (?) info button that carries the committed artifact's framing copy
    // (replaces the full-width committed intro banner).
    ARTIFACT_INFO: 'artifact-info',
    ARTIFACT_RENDER: 'artifact-render',
    // The artifact's scroll container. The comment margin measures every anchor
    // offset against THIS element, so an acceptance test that drives the page's
    // scroll must drive this one and not the window.
    DESIGN_SCROLL: 'design-scroll',
    DRAFT_FAILED: 'draft-failed',
    DRAFT_FAILURE_REASON: 'draft-failure-reason',
    DRAFT_FAILURE_RUN_LINK: 'draft-failure-run-link',
    DRAFT_FAILED_GATE_ERROR: 'draft-failed-gate-error',
    RETRY_DRAFT: 'retry-draft',
    WITHDRAW_DRAFT: 'withdraw-draft',
    // Committed-panel amendment affordances: the small rationale composer and its
    // controls. The header Amend trigger button was retired in Task 9 (dialog kept,
    // reopened by Task 10's submit bar); its testid (`committed-amend`) went with
    // it — Task 10's bar mints its own (`SUBMIT_BAR_PRIMARY`), since the same
    // button slot now carries four possible verbs, not just Amend.
    AMEND_COMPOSER: 'amend-composer',
    AMEND_RATIONALE: 'amend-rationale',
    AMEND_INCLUDE_PENDING: 'amend-include-pending',
    AMEND_SUBMIT: 'amend-submit',
    AMEND_CANCEL: 'amend-cancel',
    // 'basis changed — reconcile' warning chip (committed panel + HomeBase rows).
    STALE_CHIP: 'stale-basis-chip',
    // F45 stale banner (committed pane) + its two actions and the "mark reviewed —
    // unaffected" confirm-strip (note field + confirm/cancel).
    STALE_BANNER: 'stale-basis-banner',
    STALE_RECONCILE: 'stale-reconcile',
    STALE_MARK_REVIEWED: 'stale-mark-reviewed',
    STALE_ACK_NOTE: 'stale-ack-note',
    STALE_ACK_CONFIRM: 'stale-ack-confirm',
    STALE_ACK_CANCEL: 'stale-ack-cancel',
    // F-GTD-12: caption explaining why "mark reviewed" is disabled (amendment in flight).
    STALE_ACK_DISABLED: 'stale-ack-disabled',
    // F-GTD-18: inline error line when the acknowledge mutation failed.
    STALE_ACK_ERROR: 'stale-ack-error',
    // F-GTD-18: warning above the review gate after a contained approve/merge-window
    // fault (the session returned to awaitingReview carrying a failureReason).
    APPROVE_FAULT: 'approve-fault',
    // Compact stale marker on a spine step, keyed by slot kind.
    spineStale: (kind: string) => `spine-stale-${kind}`,
    // The submit bar (Task 10, Ruling P5): the one surface every review verb
    // (Send back / Approve / Amend / Ask) converges through, sticky at the bottom
    // of the scroll column. Task 11 keys off the root id.
    SUBMIT_BAR: 'submit-bar',
    SUBMIT_BAR_PRIMARY: 'submit-bar-primary',
    SUBMIT_BAR_CONSEQUENCE: 'submit-bar-consequence',
    // The second line beneath the consequence: what the verb will NOT do. Today
    // written only by questions staged on a rail with no question op.
    SUBMIT_BAR_NOTICE: 'submit-bar-notice',
    SUBMIT_BAR_MENU_BUTTON: 'submit-bar-menu-button',
    SUBMIT_BAR_MENU: 'submit-bar-menu',
    // A secondary (overflow) verb, keyed by its action ('withdraw' / 'retry').
    submitBarMenuItem: (action: string) => `submit-bar-menu-item-${action}`,
  },
  Mission: {
    // The Mission artifact's renderer (MissionView): Vision + Mission Statement
    // as prose, Business Objectives as a CommentableList. Root only — every
    // element inside it is reached by its comment anchor, not by a testid.
    // See UseCaseCarousel.ROOT for why the root id exists.
    ROOT: 'mission-view',
  },
  Glossary: {
    // The glossary reference widget (GlossaryView): search + Four-Questions
    // filter chips + the grouped, alphabetized term list.
    ROOT: 'glossary-view',
    SEARCH: 'glossary-search',
    // The search field's clear (×) button, shown only while the query is non-empty.
    CLEAR: 'glossary-clear',
    // The "All · N" reset chip.
    CHIP_ALL: 'glossary-chip-all',
    // A category filter chip, keyed by its Four-Questions BASE label
    // (Who/What/How/Where/Uncategorized — refined How-* sub-labels roll up).
    chip: (base: string) => `glossary-chip-${base}`,
    // A category section header, keyed by its (possibly refined) display label.
    section: (label: string) => `glossary-section-${label}`,
    // The "no terms match" filtered-empty state.
    EMPTY: 'glossary-empty',
    // The per-term usage chip row (cross-artifact whole-word joins), keyed by the
    // item's original-array index (the same identity the comment anchors use).
    usage: (index: number) => `glossary-usage-${String(index)}`,
    // One usage chip-link on that row (→ the used-in step), keyed by index + step kind.
    usageLink: (index: number, kind: string) => `glossary-usage-link-${String(index)}-${kind}`,
  },
  VolatilityMap: {
    // The volatilities artifact's two-lane single-select map (VolatilityMap).
    ROOT: 'volatility-map',
    // One lane listbox, keyed by its Löwy axis value (the adapters Axis union).
    lane: (axis: string) => `volatility-lane-${axis}`,
    // One chip (role=option), keyed by the point's index in the flat points
    // array — the comment-anchor identity ($.items[n]).
    chip: (index: number) => `volatility-chip-${String(index)}`,
    // The side-rail inspect card for the selected volatility + its clear (×).
    DETAIL: 'volatility-detail',
    DETAIL_CLOSE: 'volatility-detail-close',
    // The side-rail summary shown when nothing is selected.
    SUMMARY: 'volatility-summary',
    // The compact axes-overview SVG above the lanes (decorative for AT — the
    // lanes are the accessible surface; dots are pointer-clickable only).
    AXES: 'volatility-axes',
    // One clickable dot in the axes overview, keyed by the SAME flat points
    // index as chip() — clicking selects the same item as the lane chip.
    dot: (index: number) => `volatility-dot-${String(index)}`,
    // The rejected-candidates disclosure (GatePanel button pattern) + its rows,
    // keyed by the candidate's index in the model's `rejected` array.
    REJECTED_TOGGLE: 'volatility-rejected-toggle',
    REJECTED_LIST: 'volatility-rejected-list',
    rejectedItem: (index: number) => `volatility-rejected-${String(index)}`,
    // Navigable join on the detail card: "Encapsulated by" component links
    // (→ Architecture step, keyed by owner position). The trace-id links went with
    // the Required Behaviors step — the ids still render, as plain provenance text.
    ownerLink: (index: number) => `volatility-owner-link-${String(index)}`,
  },
  Architecture: {
    // The renderer's own root (see UseCaseCarousel.ROOT for why these exist).
    ROOT: 'architecture-view',
    VIEW_SWITCH: 'arch-view-switch',
    VIEW_STATIC: 'static',
    VIEW_DYNAMIC: 'dynamic',
    VIEW_PERSPECTIVE: 'perspective',
    // The 4th lens on the same System artifact: the committed deployment
    // topology (DeploymentFlow, the same one the Deployment & Operations step
    // renders). Instance-less like Static — no companion picker.
    VIEW_DEPLOYMENT: 'deployment',
    DYNAMIC_PICKER: 'arch-dynamic-picker',
    PERSPECTIVE_PICKER: 'arch-perspective-picker',
    // Dynamic step-through Prev/Next controls (F-QA2-51 testability).
    DYNAMIC_STEP_PREV: 'arch-dynamic-step-prev',
    DYNAMIC_STEP_NEXT: 'arch-dynamic-step-next',
    // The owning use case's WALKTHROUGH, rendered beside the call chain in the
    // dynamic lens: the stepper that drives it (founder QA round 2). Absent when
    // the view links no use case with a diagram (the chain then runs full-width
    // and pages itself with DYNAMIC_STEP_PREV/NEXT).
    DYNAMIC_ACTIVITY_TRACE: 'arch-dynamic-activity-trace',
    // The call-chain caption in fragment mode: the calls the walkthrough's
    // current step realizes, or "No realization for this step".
    DYNAMIC_FRAGMENT: 'arch-dynamic-fragment',
    // The anti-functional-decomposition badge on a C4 node (a Manager/Engine/
    // ResourceAccess encapsulating no identified volatility), keyed by component id.
    noVolatility: (componentId: string) => `arch-no-volatility-${componentId}`,
    // Design-Health structure findings joined onto the diagram (findingOverlays):
    // the badge on an offending relationship edge (keyed by its from/to pair), the
    // badge on an offending component node, and the legend count chip (a read-only
    // count since the Design Health step retired).
    findingEdge: (from: string, to: string) => `arch-finding-edge-${from}-${to}`,
    findingNode: (componentId: string) => `arch-finding-node-${componentId}`,
    /** One C4 component card in any PerspectiveFlow/architecture canvas. */
    c4Node: (componentId: string) => `arch-c4-node-${componentId}`,
    FINDING_COUNT: 'arch-finding-count',
    // Task 6 (call-chain rollout): the per-view CC verdict roll-up (viewVerdict),
    // rendered beside DYNAMIC_PICKER — "15/15 realized · CC clean" / "0/7
    // realized · pending" / "N CC findings" / "N/M realized".
    VIEW_VERDICT: 'arch-view-verdict',
    // The FragmentBar CC-checks chip ("CC checks · passing" / "CC checks · N
    // findings here" — "here" qualifies the step-scoped count against
    // VIEW_VERDICT's view-scoped one, fix round 1 FINDING 2). A read-only count
    // since the Design Health step retired, present only when findings context is
    // loaded (statusBySeq defined).
    CC_CHECKS_CHIP: 'arch-cc-checks-chip',
  },
  // The Deployment & Operations Model page is retired, and every testid in its old
  // `Deployment` namespace (profile switch, knobs, trust, infra, doctrine, objective
  // links) went with it. The committed TOPOLOGY still renders — as the Architecture
  // step's Deployment lens — under Architecture.VIEW_DEPLOYMENT above; DeploymentFlow's
  // own nodes carry no testids of their own (uitests select them structurally by
  // xyflow's generated `.react-flow__node` class).
  GatePanel: {
    ROOT: 'gate-panel',
    APPROVE: 'gate-approve',
    APPROVE_CONFIRM: 'gate-approve-confirm',
    APPROVE_CANCEL: 'gate-approve-cancel',
    SENDBACK: 'gate-sendback',
    WITHDRAW: 'gate-withdraw',
    FINDINGS: 'findings',
    // Banner naming the open-comment count that blocks approve.
    OPEN_BLOCK: 'gate-open-block',
    // Graceful FailedPrecondition surface after an approve race.
    GATE_ERROR: 'gate-error',
  },
  // The comment COMPOSER, which moved out of the deleted ChatRail into the foot
  // of the margin. The ids keep their `chat-*` spelling so the existing uitests
  // selectors keep resolving; Task 11 renames them along with its own specs.
  // `ASK` retired (Task 10, Ruling P17): the Ask verb moved out of the composer
  // into the submit bar (DesignExperience.SUBMIT_BAR) — see submitBarMenuItem/
  // SUBMIT_BAR_PRIMARY above. `RAIL` and `commentAnchor` are gone too: nothing
  // renders the rail, and an anchor is carried as a `data-comment-anchor`
  // JSONPath on the host element and observed through `Comments.ARMED_ANCHOR`,
  // never as a `comment-anchor-N` testid.
  Chat: {
    TOGGLE: 'chat-toggle',
    SEND: 'chat-send',
    INPUT: 'chat-input',
    // Composer type/addressee pickers (question-comments' addressee).
    TYPE_CHANGE_REQUEST: 'chat-type-change-request',
    TYPE_QUESTION: 'chat-type-question',
    ADDRESSEE_PM: 'chat-addressee-pm',
    ADDRESSEE_ARCHITECT: 'chat-addressee-architect',
  },
  Margin: {
    ROOT: 'comment-margin',
    UNPLACED: 'comment-margin-unplaced',
    // The IN-PLACE draft card (Task 8b): opened by arming a row (level with that
    // row) or by ADD_NOTE (free-form, in the unplaced group). Carries the type
    // toggle, the text field, Cancel and Comment. Replaces the foot composer this
    // testid used to name — the id is kept so acceptance selectors still resolve.
    COMPOSER: 'comment-margin-composer',
    // Opens a FREE-FORM (unanchored) draft card. The only composer affordance the
    // margin owns itself, now that arming a row composes in place.
    ADD_NOTE: 'comment-margin-add-note',
    // The line an open draft card shows once CommentContext's re-anchor guard has
    // refused another row's comment button on its behalf — so the refusal is
    // explained rather than read as a dead button.
    DRAFT_BLOCKING: 'comment-margin-draft-blocking',
    card: (id: string) => `margin-card-${id}`,
    reply: (id: string) => `margin-reply-${id}`,
    resolve: (id: string) => `margin-resolve-${id}`,
    reopen: (id: string) => `margin-reopen-${id}`,
    // The line on a CONSTRUCTION round's open question saying a PERSON will answer it, and
    // who (founder ruling 2026-09-28). Absent on a design round's thread, which an agent
    // answer job does reach.
    humanAnswer: (id: string) => `margin-human-answer-${id}`,
    // A STAGED (posted locally, not yet sent) note, keyed by its accumulator index.
    staged: (n: number) => `margin-staged-${String(n)}`,
    stagedDiscard: (n: number) => `margin-staged-discard-${String(n)}`,
  },
  // Comment-anchoring affordances that arm a CommentContext anchor from a
  // diagram surface or a text selection. Diagram edges/nodes arm on CLICK (React
  // Flow's `selected` state is inert in these controlled graphs), so the two
  // click-armed surfaces expose no button of their own — assert via ARMED_ANCHOR.
  Comments: {
    // Floating "Comment" button over a non-collapsed text selection (mouse OR keyboard).
    SELECTION_POPOVER: 'comment-selection-popover',
    // Dynamic sequence-view per-step comment button (in the step caption bar).
    STEP_COMMENT: 'comment-step',
    // Use-case-as-a-whole comment button (next to the use-case picker).
    USECASE_COMMENT: 'comment-usecase',
    // Invisible probe reflecting the currently-armed anchor (data-anchor-* attrs).
    // Static-edge + deployment-node arming (click-only) is observed through this.
    ARMED_ANCHOR: 'comment-armed-anchor',
    // The shared CommentableList primitive (role=list) that makes any itemized
    // artifact keyboard-navigable and item-granular-commentable.
    LIST: 'comment-list',
    // A CommentableList row (role=listitem), keyed by the caller-supplied item key.
    listItem: (key: string) => `comment-list-item-${key}`,
    // The per-row "Comment on this item" button inside a CommentableList row.
    listItemComment: (key: string) => `comment-list-item-button-${key}`,
  },
  // The `ProjectDesign` namespace (SDP_ASSEMBLE, ADVANCE_*) went with the
  // project-design screen: the SDP review is an M0 gate task in the Activity
  // Experience now, and its commit-then-advance failures are `Activity.ADVANCE_*`.
  Construction: {
    // WHAT IS LEFT OF THE CONSOLE. The tab shell went in Task 13; the LENS SHELL
    // that replaced it (toolbar, LIST tree, GRAPH canvas, the shared detail pane
    // and its bodies, the artifact frame and the focus view) went in stage 5,
    // when the Plan and the Activity Experience took over — and every id those
    // surfaces placed went with them (orphaned-identifier guard, stage 4b2). What
    // survives here is what the Plan still mounts: the TASKS lens, the Begin /
    // Resume controls and their confirm step, the provenance marks, and the
    // artifact renderers the Activity Experience reaches through ArtifactPanel.
    // A rebuilt surface mints its own ids rather than reviving stale ones.
    AWAITING: 'construction-awaiting',
    // Deterministic component testing (spec §6.4): a component's scenario plan
    // (the `stp` / `stpReview` tasks) and its test run (the `testing` task).
    SCENARIO_PLAN_VIEW: 'construction-scenario-plan-view',
    /** The selected scenario's binding standing: bound / n/m bound / unbound / skipped. */
    SCENARIO_BINDING_CHIP: 'construction-scenario-binding-chip',
    /** The plain statement under an unbound scenario's step-through. */
    SCENARIO_UNBOUND: 'construction-scenario-unbound',
    /** The selected scenario's header: use case, trigger, actors, guards taken. */
    SCENARIO_HEADER: 'construction-scenario-header',
    /** One stimulus row (data-seq): caller → component.op as its principal, inputs, outcome, probes. */
    SCENARIO_STIMULUS: 'construction-scenario-stimulus',
    /** A stimulus row's binding fields still owed. */
    SCENARIO_MISSING: 'construction-scenario-missing',
    /** The platform's derived skip of the selected scenario (data-skip-kind: waitsOn | noHost | incomplete). */
    SCENARIO_SKIP: 'construction-scenario-skip',
    /** What the generated test sets up before the first stimulus: entry, browser, setup, environment. */
    SCENARIO_PREAMBLE: 'construction-scenario-preamble',
    /** The route a browser scenario opens before its first step. */
    SCENARIO_ENTRY: 'construction-scenario-entry',
    /** One lowered setup call: component.op as principal, its inputs and outcome. */
    SCENARIO_SETUP_CALL: 'construction-scenario-setup-call',
    /** A stimulus's probes reading the step's effect (data-differential on each). */
    SCENARIO_PROBES: 'construction-scenario-probes',
    /** A browser step's gestures and what the user sees (immediate / final page marked). */
    SCENARIO_BROWSER_STEP: 'construction-scenario-browser-step',
    /** The scenario's path drawn on its use case's activity diagram. */
    SCENARIO_PATH: 'construction-scenario-path',
    /** The scenario's call chain: real callers, real layers, stimulus edges marked. */
    SCENARIO_CHAIN: 'construction-scenario-chain',
    TEST_RUN_PANEL: 'construction-test-run-panel',
    /** The venue artifact has expired (GitHub 410): re-run integration. */
    TEST_RUN_EXPIRED: 'construction-test-run-expired',
    /** Projected scenarios the run never reported (the gate names them too). */
    TEST_RUN_MISSING: 'construction-test-run-missing',
    /** The "Open in venue" link on the run header (GitHub run page). */
    TEST_RUN_VENUE_LINK: 'construction-test-run-venue-link',
    /** The selected scenario's filtered `go test -json` output. */
    TEST_RUN_OUTPUT: 'construction-test-run-output',
    /** The selected UI scenario's `<video>` — only ever mounted over a videoRef. */
    TEST_RUN_VIDEO: 'construction-test-run-video',
    /** "Open trace": the self-hosted Playwright trace viewer, in a new tab. */
    TEST_RUN_OPEN_TRACE: 'construction-test-run-open-trace',
    FRONTEND_VIEW: 'construction-frontend-view',
    // No live preview iframe: the app refuses to be framed (a4130340). A built
    // surface's route opens in a new tab; with none recorded, the §5.5 empty state.
    FRONTEND_OPEN_LINK: 'construction-frontend-open-link',
    FRONTEND_NO_SURFACES: 'construction-frontend-no-surfaces',
    SCENARIO_PICKER: 'construction-scenario-picker',
    BEGIN_BUTTON: 'construction-begin',
    /** The alert a failed Begin dispatch raises — failures are loud (spec §6). */
    BEGIN_ERROR: 'construction-begin-error',
    /** The note after a 200 that dispatched nothing ("Nothing to dispatch…"). */
    BEGIN_NOTE: 'construction-begin-note',
    // The confirm step in front of Begin/Resume: it names what would be
    // dispatched before anything is (BeginConfirmDialog).
    BEGIN_CONFIRM_DIALOG: 'construction-begin-confirm',
    BEGIN_CONFIRM_CANCEL: 'construction-begin-confirm-cancel',
    BEGIN_CONFIRM_DISPATCH: 'construction-begin-confirm-dispatch',
    // B1.7: a paused project offers Resume in Begin's place, with its status label.
    RESUME_BUTTON: 'construction-resume',
    PAUSED_LABEL: 'construction-paused-label',
    RESUME_OUTCOME: 'construction-resume-outcome',
    // The PAUSE control (use case pause-construction): offered while construction runs,
    // it asks for the reason the Manager requires before it sends anything.
    PAUSE_BUTTON: 'construction-pause',
    PAUSE_DIALOG: 'construction-pause-dialog',
    PAUSE_REASON: 'construction-pause-reason',
    PAUSE_CONFIRM: 'construction-pause-confirm',
    PAUSE_CANCEL: 'construction-pause-cancel',
    PAUSE_OUTCOME: 'construction-pause-outcome',
    TASKS_PAUSED_LABEL: 'construction-tasks-paused-label',
    beginConfirmCandidate: (activityId: string) => `construction-begin-candidate-${activityId}`,
    /** A TASKS row's pending-note line (pendingNotes.ts). */
    tasksPendingNote: (key: string) => `construction-tasks-pending-note-${key}`,
    // The TASKS lens (Stage C) — one row per decision the pipeline is stopped on
    // (tasks/owedWork.ts), keyed by the item's own key
    // (`<activityId>:<gateTask>:<round>` or `<activityId>:<reason>`).
    TASKS_LENS: 'construction-tasks-lens',
    TASKS_HEADLINE: 'construction-tasks-headline',
    TASKS_SLOTS: 'construction-tasks-slots',
    TASKS_POLICY_BANNER: 'construction-tasks-policy-banner',
    TASKS_POLICY_SUMMARY: 'construction-tasks-policy-summary',
    TASKS_POLICY_LINK: 'construction-tasks-policy-link',
    TASKS_TABLE: 'construction-tasks-table',
    TASKS_EMPTY: 'construction-tasks-empty',
    TASKS_EMPTY_COUNTS: 'construction-tasks-empty-counts',
    TASKS_RESUME: 'construction-tasks-resume',
    // Probes with no answer (architect Q1): "Checking N…" / "Couldn't check N…".
    TASKS_UNCHECKED: 'construction-tasks-unchecked',
    TASKS_UNCHECKED_RETRY: 'construction-tasks-unchecked-retry',
    // "1 shown · 3 owed" when the toolbar hides owed decisions (review I4).
    TASKS_FILTERED: 'construction-tasks-filtered',
    tasksRow: (key: string) => `construction-tasks-row-${key}`,
    tasksCell: (key: string, column: string) => `construction-tasks-${column}-${key}`,
    tasksReview: (key: string) => `construction-tasks-review-${key}`,
    tasksSteer: (key: string, action: string) => `construction-tasks-steer-${action}-${key}`,
    tasksGitHub: (key: string) => `construction-tasks-github-${key}`,
    tasksFlow: (key: string) => `construction-tasks-flow-${key}`,
    // The provenance axis (Stage B Task 7) — orthogonal to state. The rail rides
    // every tier; the `≈ RECONSTRUCTED` badge rides GROUP headers only (tier 1
    // and tier 2), so a screen of task rows never fills with chips.
    PROVENANCE_RAIL: 'construction-provenance-rail',
    PROVENANCE_BADGE: 'construction-provenance-badge',
  },
  // The GIT-FORWARD per-activity row cluster (U-SPA-GIT: ROW_META, PR_LINK,
  // BRANCH, MERGED, CR_LABEL, ARCH_APPROVED, ciStatus) was the construction
  // tracker's chrome, and no surface has rendered it since the tracker retired.
  // The `Git` namespace went with it; a surface that shows a branch or a PR again
  // mints its own ids.
  ServiceContract: {
    ROOT: 'service-contract-view',
    TAB_CODE: 'service-contract-tab-code',
    TAB_COMPONENT: 'service-contract-tab-component',
    TAB_DYNAMIC: 'service-contract-tab-dynamic',
    TAB_FACETS: 'service-contract-tab-facets',
    REVISION_HISTORY: 'service-contract-revision-history',
    revisionRow: (rev: string) => `service-contract-revision-${rev}`,
    /** The Component tab's relationships view (PerspectiveFlow over system.relationships). */
    COMPONENT_FLOW: 'service-contract-component-flow',
    /** The status chip — rendered only when a contract records a status. */
    STATUS_CHIP: 'service-contract-status-chip',
    FACETS_EMPTY: 'service-contract-facets-empty',
    // The Code tab below 900px (designer check B1): every op as an HTML row, 12px
    // mono and wrapping, each expanding inline into its request / response / error
    // tables. The canvas draws in the focus view only.
    SIGNATURE_LIST: 'service-contract-signature-list',
    opRow: (index: number) => `service-contract-op-${String(index)}`,
    OP_SIGNATURE: 'service-contract-op-signature',
    OP_STRUCTS: 'service-contract-op-structs',
    /** "Open diagram in focus view" at the top of the list. */
    OPEN_FOCUS: 'service-contract-open-focus',
    /** The focus view's list form, when the window leaves no room for the canvas. */
    CANVAS_NEEDS_ROOM: 'service-contract-canvas-needs-room',
    /** The needs-room note's "collapse the side panel" — the canvas then has room. */
    CANVAS_NEEDS_ROOM_COLLAPSE: 'service-contract-canvas-needs-room-collapse',
    /** The code canvas's one caption, above it. */
    CODE_CANVAS_CAPTION: 'service-contract-code-canvas-caption',
    /** The code canvas's «interface» node. */
    CODE_INTERFACE_NODE: 'service-contract-code-interface',
    /** One field row of a real struct's table in the list. */
    FIELD_ROW: 'service-contract-field-row',
    /** The canvas itself (ContractCodeFlow), drawn in the focus view only. */
    CODE_CANVAS: 'service-contract-code-canvas',
    /** The utilities a component may reach, as one line in place of their nodes. */
    UTILITIES_LINE: 'service-contract-utilities-line',
    /** One struct card of an expanded op on the canvas (data-struct, data-role). */
    STRUCT_CARD: 'service-contract-struct-card',
    /** The code canvas's own frame (the drawing area, under its legend). */
    CODE_CANVAS_FRAME: 'service-contract-code-canvas-frame',
    /** A real struct's name — a header over its fields (list and canvas). */
    STRUCT_NAME: 'service-contract-struct-name',
    /** A primitive or alias param: one row, `tickID  string` (list and canvas). */
    PARAM_ROW: 'service-contract-param-row',
    /** The pane's Component tab as text: one row per caller or callee. */
    neighbourRow: (componentId: string) => `service-contract-neighbour-${componentId}`,
  },
  Operations: {
    ROOT: 'operations-console',
    TAB_STATUS: 'operations-tab-status',
    TAB_DEPLOYMENTS: 'operations-tab-deployments',
    TAB_SCALING: 'operations-tab-scaling',
    TAB_INTERVENTIONS: 'operations-tab-interventions',
    STATUS_TAB: 'operations-status-tab',
    DEPLOYMENTS_TAB: 'operations-deployments-tab',
    SCALING_TAB: 'operations-scaling-tab',
    INTERVENTIONS_TAB: 'operations-interventions-tab',
    AWAITING: 'operations-awaiting',
    DEPLOY_BUTTON: 'operations-deploy',
    SCALE_BUTTON: 'operations-scale',
    AUTOSCALER_POLICY_BUTTON: 'operations-autoscaler-policy',
    WITHDRAW_BUTTON: 'operations-withdraw',
    BILLING_LINK: 'operations-billing-link',
    // Register the delivered system for operation (use case register-a-delivered-
    // system-for-operation): the button opens the form; the result names the
    // head-state version the registration recorded.
    REGISTER_BUTTON: 'operations-register',
    REGISTER_FORM: 'operations-register-form',
    REGISTER_CUSTOMER_ID: 'operations-register-customer-id',
    REGISTER_PROJECT_REF: 'operations-register-project-ref',
    REGISTER_BUNDLE_REF: 'operations-register-bundle-ref',
    REGISTER_SUBMIT: 'operations-register-submit',
    REGISTER_RESULT: 'operations-register-result',
  },
  ChangeRequests: {
    ROOT: 'change-requests-screen',
    CLOSE: 'change-requests-close',
    INTAKE_OPEN: 'change-requests-intake-open',
    INTAKE_TITLE: 'change-requests-intake-title',
    INTAKE_BODY: 'change-requests-intake-body',
    INTAKE_SUBMIT: 'change-requests-intake-submit',
    INTAKE_CANCEL: 'change-requests-intake-cancel',
    EMPTY_STATE: 'change-requests-empty',
  },
  Subproject: {
    ROOT: 'subproject-flow-screen',
    NOT_READY: 'subproject-flow-not-ready',
    BACK: 'subproject-flow-back',
  },
  Billing: {
    ROOT: 'billing-screen',
    PENDING_STATE: 'billing-pending',
    HOME_LINK: 'billing-home-link',
    CYCLE_LOOKUP: 'billing-cycle-lookup',
    CUSTOMER_ID_INPUT: 'billing-customer-id',
    CYCLE_ID_INPUT: 'billing-cycle-id',
    CYCLE_LOOKUP_SUBMIT: 'billing-cycle-lookup-submit',
    CYCLE_RESULT: 'billing-cycle-result',
    CYCLE_OUTCOME: 'billing-cycle-outcome',
    // Payment onboarding (use case onboard-a-new-customer): open it for a deployed app
    // (billingManager.OnboardPaymentIntegration), then register the customer's payment
    // instrument (billingManager.RegisterCustomer). Each step shows what it returned; a
    // refusal shows under its own id.
    ONBOARDING: 'billing-onboarding',
    ONBOARD_APP_ID_INPUT: 'billing-onboard-app-id',
    ONBOARD_SUBMIT: 'billing-onboard-submit',
    ONBOARD_RESULT: 'billing-onboard-result',
    ONBOARD_REFUSED: 'billing-onboard-refused',
    REGISTER_CUSTOMER_ID_INPUT: 'billing-register-customer-id',
    REGISTER_PROJECT_ID_INPUT: 'billing-register-project-id',
    REGISTER_SUBMIT: 'billing-register-submit',
    REGISTER_RESULT: 'billing-register-result',
    REGISTER_REFUSED: 'billing-register-refused',
  },
  Team: {
    ROOT: 'team-screen',
    roleCard: (id: string) => `team-role-card-${id}`,
    CHARTER_DRAWER: 'team-charter-drawer',
    CHARTER_CLOSE: 'team-charter-close',
    TOGGLE_PROMPT: 'team-charter-toggle-prompt',
  },
  SdpReview: {
    ROOT: 'sdp-review',
    GATE: 'sdp-gate',
    COMMIT: 'sdp-commit',
    REJECT_ALL: 'sdp-reject-all',
    REJECT_FEEDBACK: 'sdp-reject-feedback',
    REJECT_SUBMIT: 'sdp-reject-submit',
    optionCard: (optionId: string) => `sdp-option-${optionId}`,
    // The grace-window REVOKE on a decided M0 gate (commit-to-a-project-option/revoke):
    // the strip, its button, and the line a refusal (window closed) writes.
    REVOKE_STRIP: 'sdp-revoke-strip',
    REVOKE: 'sdp-revoke',
    // What a reject-all or a revoke the server refused said, verbatim.
    DECISION_ERROR: 'sdp-decision-error',
  },
  // The `Gate` namespace was a second, older spelling of the design gate's
  // controls (STAGE_CHIP, REQUEST_DRAFT_BUTTON, APPROVE_BUTTON, …) that no
  // component ever placed. `GatePanel` above is the one the gate renders.
  Common: {
    ERROR_ALERT: 'error-alert',
    LOADING: 'loading-indicator',
  },
  // The SP1 capture-seam episodes panel (Task 10) — mounted under a construction
  // activity's screen. Per-row/per-episode ids append the row's KEY (episodeRowKey in
  // components/episodes/episodeRowKey.ts): the task and attempt the episode served
  // (`construction-1`), which is what a run arranged, never the id the venue minted
  // for it; an episode with no attempt key keeps its episode id.
  Episodes: {
    PANEL: 'episodes-panel',
    episodeRow: (rowKey: string) => `episodes-row-${rowKey}`,
    TIMELINE: 'episode-timeline',
    LINEAGE_TREE: 'episode-lineage-tree',
    EXPORT_MENU_BUTTON: 'episodes-export-menu',
    EXPORT_JSON: 'episode-export-json',
    EXPORT_CSV: 'episode-export-csv',
    outcomeChip: (rowKey: string) => `episode-outcome-chip-${rowKey}`,
    TIMELINE_FILTER: 'episode-timeline-filter',
    /** The panel header's count, plus the optional scope caption after it. */
    HEADER_COUNT: 'episodes-header-count',
  },
  // The branching activity-lifecycle stepper (components/activity/LifecycleGraph):
  // one pip per internal task of an activity (Figure A-1), plus the per-node
  // revision menu (right-click / ContextMenu key / the active pill's caret), and the
  // body's revision select it is a shortcut to.
  ActivityLifecycle: {
    GRAPH: 'lifecycle-graph',
    MINI: 'lifecycle-graph-mini',
    /** The graph's own horizontal scroller (scroll lens): the selected task is
     *  always scrolled into it. */
    SCROLLER: 'lifecycle-graph-scroller',
    /** The two lenses: actual size, scrolling — and every task fitted on screen
     *  (scaled to the width, or wrapped into phase rows where scaling would make
     *  the pips too small to hit). Exclusive; the choice outlives the screen. */
    LENS_SCROLL: 'lifecycle-lens-scroll',
    LENS_FIT: 'lifecycle-lens-fit',
    /** The fit lens's wrapped form (narrow widths): every task as a chip, by phase. */
    WRAP: 'lifecycle-graph-wrap',
    node: (nodeId: string) => `lifecycle-node-${nodeId}`,
    nodeMenuButton: (nodeId: string) => `lifecycle-node-menu-${nodeId}`,
    phase: (phaseId: string) => `lifecycle-phase-${phaseId}`,
    REVISION_MENU: 'lifecycle-revision-menu',
    REVISION_SELECT: 'lifecycle-revision-select',
    revisionOption: (n: number) => `lifecycle-revision-option-${String(n)}`,
    laneLabel: (nodeId: string) => `lifecycle-lane-label-${nodeId}`,
    revisionItem: (nodeId: string, n: number) => `lifecycle-revision-${nodeId}-${String(n)}`,
  },
  // The per-activity ACTIVITY EXPERIENCE (`/project/$projectId/activity/$activityId`),
  // stage 5. Every id here has a named placing site in the stage plan (Task 7's
  // table): SCREEN lands with the route, the rest with the bodies in Tasks 8-10.
  // An id declared here and never placed on an element is the same failure as an
  // id asserted by a test and never declared.
  Activity: {
    SCREEN: 'activity-screen',
    EYEBROW: 'activity-eyebrow',
    DISPATCH_BODY: 'activity-dispatch-body',
    REVIEW_BODY: 'activity-review-body',
    REVIEWERS_STRIP: 'activity-reviewers-strip',
    REVIEW_SET_ERROR: 'activity-review-set-error',
    TASK_FACTS: 'activity-task-facts',
    SUB_ATTEMPTS: 'activity-sub-attempts',
    // The dispatch body's own timeline: the ONE episode of the revision on screen. Not
    // Episodes.TIMELINE, which is the expanded row of the activity's episode list
    // below the body; both can be on screen at once.
    REVISION_TIMELINE: 'activity-revision-timeline',
    HISTORY_BANNER: 'activity-history-banner',
    BACK_TO_LATEST: 'activity-back-to-latest',
    HISTORY_CAPTION: 'activity-history-caption',
    REVISION_NOTE: 'activity-revision-note',
    ADVANCE_ERROR: 'activity-advance-error',
    ADVANCE_RETRY: 'activity-advance-retry',
    ADVANCE_ANYWAY: 'activity-advance-anyway',
    ARTIFACT_PANEL: 'activity-artifact-panel',
    ARTIFACT_UNAVAILABLE: 'activity-artifact-unavailable',
    // The PM coverage table on the core-use-cases review task (FPC Task 2.14) and one row per path.
    COVERAGE_PANEL: 'activity-coverage-panel',
    COVERAGE_ROW: 'activity-coverage-row',
    AMEND_ARCHITECTURE: 'activity-amend-architecture',
    // The AMEND exit on a COMMITTED design slot (use case add-a-use-case-to-an-in-flight-
    // project/capture-uc): this opens the composer, which reuses the DesignExperience
    // AMEND_COMPOSER / AMEND_RATIONALE / AMEND_SUBMIT / AMEND_CANCEL ids, so one selector
    // set names the amendment on every surface that offers it.
    AMEND_OPEN: 'activity-amend-open',
    AMEND_ERROR: 'activity-amend-error',
    // The research corpus asked for on the requirements activity's FIRST dispatch (use
    // case manage-projects/capture-research): the panel itself carries the
    // DesignExperience RESEARCH_INPUT* ids; this is the refusal line under it.
    RESEARCH_ERROR: 'activity-research-error',
    // What the M0 gate's cost was computed on, when part of it was ASSUMED
    // (m0CostBasis.ts). Absent whenever nothing was.
    COST_BASIS: 'activity-cost-basis',
    // The operator's two overrides (Task 14, ruling 3). ONE of STEER / REOPEN is
    // rendered, never both and never a disabled one: the two mean different things
    // and only the activity's liveness says which is possible.
    OVERRIDE_BAR: 'activity-override-bar',
    OVERRIDE_NOTE: 'activity-override-note',
    OVERRIDE_ERROR: 'activity-override-error',
    STEER: 'activity-steer',
    REOPEN: 'activity-reopen',
    reviewerChip: (role: string) => `activity-reviewer-${role}`,
  },
  // The PLAN (`/project/$projectId/plan?lens=list|graph|tasks`), stage 5 — the one
  // surface that replaces the construction console's three lenses. SCREEN lands
  // with the route; the lens toggle, list and graph ids land in Task 11.
  Plan: {
    SCREEN: 'plan-screen',
    LENS_LIST: 'plan-lens-list',
    LENS_GRAPH: 'plan-lens-graph',
    LENS_TASKS: 'plan-lens-tasks',
    LIST: 'plan-list',
    GRAPH: 'plan-graph',
    M0_DIVIDER: 'plan-m0-divider',
    GUTTER: 'plan-gutter',
    UNPLACED_NOTE: 'plan-unplaced-note',
    row: (activityId: string) => `plan-row-${activityId}`,
    tile: (activityId: string) => `plan-tile-${activityId}`,
    milestone: (id: string) => `plan-milestone-${id}`,
    gutterRow: (row: string) => `plan-gutter-${row}`,
  },
  // The project's STATE HISTORY (`/project/$projectId/history`, use case
  // view-the-project-state-log): every recorded change the head state carries, newest
  // first, each one drillable into what it recorded.
  StateHistory: {
    SCREEN: 'state-history-screen',
    LIST: 'state-history-list',
    EMPTY: 'state-history-empty',
    entry: (key: string) => `state-history-entry-${key}`,
    DETAIL: 'state-history-detail',
    // The honest line under a drilled change: the typed diff against its parent
    // commit is not on the read model yet.
    DIFF_UNAVAILABLE: 'state-history-diff-unavailable',
  },
  // The preview build's own chrome (src/previewShell/, design-renderer-data.md
  // §2′.1): the loud banner a fixture miss or a blocked request raises, and the
  // honest error page for a ?screen=&state= the build does not carry.
  Preview: {
    ALARM: 'preview-alarm',
    ERROR_PAGE: 'preview-error-page',
  },
} as const;
