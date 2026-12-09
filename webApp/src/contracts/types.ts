/**
 * App-facing types + constants for the SPA.
 *
 * The generated `schema.ts` is the SOLE wire contract (consumed by the api layer
 * via the openapi-fetch client). The new server OAS encodes enums as integer
 * ordinals and uses per-manager namespaced, PascalCase view shapes. The SPA's
 * screens/state-machines are written against stable lowerCamel STRING enums and
 * camelCase view shapes, so the api layer (hooks + wire.ts) maps wire→app at the
 * boundary; everything below is that app-facing contract.
 *
 * Artifact MODEL payload types are now DERIVED from the generated typed OAS
 * (schema.ts `Model*`, RC1 of appgen step-4) rather than hand-mirrored — the old
 * `models.ts` mirror is deleted. Consumers keep importing model types from here.
 */
import type { components } from './schema';
import type {
  ARTIFACT_STAGE_GO_VARNAMES,
  EpisodeKind,
  EpisodeOutcome,
  FailureReason,
  ProjectRunState,
  UIActionKind,
  UIObservableKind,
} from './enums.gen';

type S = components['schemas'];

/** The literal-number union of a const tuple's valid indices (0..N-1). Used to
 *  re-derive an ordinal type from a generated `as const` table's length instead
 *  of hand-pinning the count, so a Go enum member add/remove changes the union
 *  here too rather than silently going stale. */
type TupleIndices<T extends readonly unknown[]> =
  Exclude<keyof T, keyof unknown[]> extends infer K
    ? K extends `${infer N extends number}`
      ? N
      : never
    : never;

// ---------------------------------------------------------------------------
// Artifact MODEL payload types — derived from the generated typed OAS.
//
// The OAS now reflects every slot-model shape (server Go structs → jsonschema →
// schema.ts `Model*`), including the string-marshalled enums (live-marshal ground
// truth, commit a84cad5). These aliases re-point the app's model contract onto the
// generated types. Leaf string-literal unions are DERIVED from the generated field
// that carries them (byte-exact after the enum fix).
//
// Two documented drifts require refinement (generated type differs from the wire's
// true value set):
//   - FloatBand: the server's NetworkNodeCompute.band is a plain Go string (no
//     string-enum marshaller), so the OAS carries `string`. FloatBand is the ONE
//     hand-pinned union; the band field is refined onto it.
//   - slotKind / solutionKind: Go reflects the full 17-member ArtifactKind, but a
//     Solution/RiskRow/SdpOptionRow's kind is semantically always one of the 9
//     project-artifact kinds — refined back onto ProjectArtifactKind (matching the
//     deleted hand types; no behavior change).
// ---------------------------------------------------------------------------

// Phase-1 (System Design) model shapes.
export type Objective = S['ModelObjective'];
export type MissionStatement = S['ModelMissionStatement'];
export type GlossaryItem = S['ModelGlossaryItem'];
export type Glossary = S['ModelGlossary'];
export type Requirement = S['ModelRequirement'];
export type ScrubbedRequirements = S['ModelScrubbedRequirements'];
export type Axis = S['ModelVolatility']['axis'];
export type Volatility = S['ModelVolatility'];
export type Volatilities = S['ModelVolatilities'];
export type RejectedVolatility = S['ModelRejectedVolatility'];
export type RejectionClass = S['ModelRejectedVolatility']['class'];
export type ActivityNodeKind = S['ModelActivityNode']['kind'];
export type ActivityNode = S['ModelActivityNode'];
export type EdgeKind = S['ModelActivityEdge']['kind'];
export type ActivityEdge = S['ModelActivityEdge'];
export type ActivityDiagram = S['ModelActivityDiagram'];
export type Actor = S['ModelActor'];
export type Trigger = S['ModelUseCase']['trigger'];
export type Classification = S['ModelUseCase']['classification'];
export type UseCase = S['ModelUseCase'];
export type UseCaseDecision = S['ModelUseCaseDecision'];
export type CoreUseCases = S['ModelCoreUseCases'];
export type ComponentKind = S['ModelComponent']['kind'];
export type Layer = S['ModelComponent']['layer'];
export type Component = S['ModelComponent'];
export type CallMode = S['ModelRelationship']['mode'];
export type Relationship = S['ModelRelationship'];
export type DynamicView = S['ModelDynamicView'];
export type System = S['ModelSystem'];
export type DeliveryStyle = S['ModelDeploymentTopology']['deliveryStyle'];
export type DeploymentProfile = S['ModelDeploymentEnvironment']['profile'];
export type DeployContainer = S['ModelDeployContainer'];
export type ContainerInstance = S['ModelContainerInstance'];
export type InfrastructureNode = S['ModelInfrastructureNode'];
export type SoftwareSystemInstance = S['ModelSoftwareSystemInstance'];
export type DeploymentNode = S['ModelDeploymentNode'];
export type DeploymentEnvironment = S['ModelDeploymentEnvironment'];
export type DeploymentTopology = S['ModelDeploymentTopology'];
export type DeploymentPerson = S['ModelDeploymentPerson'];
export type DeploymentRelationship = S['ModelDeploymentRelationship'];
/** How a container is consumed. `spa`/`mobile`/`cli` and `agentHarness` are the frontend set. */
export type ContainerSurface = S['ModelDeployContainer']['surface'];
/** What an infrastructure node or external system does — `gateway`, `identityProvider`, … */
export type ElementRole = S['ModelInfrastructureNode']['role'];
export type ConstructionVenue = S['ModelConstructionVenue'];
export type InfraBlock = S['ModelInfraBlock'];
export type TrustSummaries = S['ModelTrustSummaries'];
/**
 * Per-app autoscaling knobs (Löwy Autoscaling-Policy instance, present only under the
 * deployed-operated scenario). The generated OAS carries `scalingPolicy` as `unknown`
 * — the Go field is an omitempty pointer the jsonschema emitter widened — so this is
 * the ONE hand-pinned refinement for the deployment-ops model (mirrors the FloatBand
 * drift above). The concrete shape is the ScalingPolicy Go struct (models_phase1.go);
 * DeploymentOperationsModel refines the loose field onto it.
 */
export interface ScalingPolicy {
  scaleToZero: boolean;
  minInstances: number;
  maxInstances: number;
  targetUtilizationPct: number;
}
/**
 * The Deployment & Operations Model (slot 6, wire kind `operationalConcepts`): the
 * per-project SELECTIONS the customer ratifies (scenario / venue / review policy /
 * scaling / infra blocks), the three customer trust summaries, and the deployment
 * topology view. `scalingPolicy` is refined off the loose generated `unknown` and
 * stays optional — absent under the deployed-not-operated scenario.
 */
export type DeploymentOperationsModel = Omit<
  S['ModelDeploymentOperationsModel'],
  'scalingPolicy'
> & { scalingPolicy?: null | ScalingPolicy };
/** The wire kind stays `operationalConcepts`; the type is the reshaped model. */
export type OperationalConcepts = DeploymentOperationsModel;
export type CheckStatus = S['ModelCheckItem']['status'];
export type CheckItem = S['ModelCheckItem'];
export type StandardCheck = S['ModelStandardCheck'];

// Phase-2 (Project Design) model shapes.
export type Money = S['ModelMoney'];
export type UsageAssumption = S['ModelUsageAssumption'];
export type SettlementTerms = S['ModelSettlementTerms'];
export type PlanningAssumptionsModel = S['ModelPlanningAssumptions'];
export type ActivityItem = S['ModelActivityItem'];
export type ActivityListModel = S['ModelActivityList'];
export type NetworkDependency = S['ModelNetworkDependency'];
/** Float-criticality band (Löwy ch.8 §2). Hand-pinned: the server's band field is a
 *  plain Go string, so no generated union carries it. The value flows from the generated
 *  `NetworkNodeCompute.band` (typed `string`) and is narrowed to FloatBand at the one
 *  view-building site in projectAdapters. */
export type FloatBand = 'critical' | 'red' | 'yellow' | 'green';
/**
 * The deployment diagram's live health overlay states (operations-argocd-
 * deployment Task 12, spec D10) — the two-state colourable domain the server
 * (QueryDeploymentHealth) has already collapsed OperationsHealthState down to;
 * Neutral is dropped before a wire response ever becomes this type (see
 * useDeploymentHealth.ts). Hand-pinned here, not derived from `S`, because both
 * the hooks layer (useDeploymentHealth.ts) and the components layer
 * (components/flow/deploymentHealth.ts) need it and the import boundary DAG lets
 * each reach `contracts` but not each other.
 */
export type HealthState = 'Healthy' | 'Unhealthy';
export type NetworkNodeCompute = S['ModelNetworkNodeCompute'];
export type NetworkSummary = S['ModelNetworkSummary'];
export type NetworkMilestone = S['ModelNetworkMilestone'];
export type NetworkModel = S['ModelNetwork'];
/** drift: generated `slotKind` is the full 17-kind ArtifactKind; refined to the 9 project kinds
 *  (a Solution's slotKind is always a solution kind — matches the deleted hand type). */
export type SolutionModel = Omit<S['ModelSolution'], 'slotKind'> & {
  slotKind: ProjectArtifactKind;
};
/** drift: generated `solutionKind` is the full 17-kind ArtifactKind; refined to the 9 project kinds. */
export type RiskRow = Omit<S['ModelRiskRow'], 'solutionKind'> & {
  solutionKind: ProjectArtifactKind;
};
/** RiskModel.rows refined so the narrowed RiskRow.solutionKind propagates through the container. */
export type RiskModelModel = Omit<S['ModelRiskModel'], 'rows'> & { rows: null | RiskRow[] };
/** drift: generated `solutionKind` is the full 17-kind ArtifactKind; refined to the 9 project kinds. */
export type SdpOptionRow = Omit<S['ModelSdpOptionRow'], 'solutionKind'> & {
  solutionKind: ProjectArtifactKind;
};
/** SdpReview.options refined so the narrowed SdpOptionRow.solutionKind propagates. */
export type SdpReviewModel = Omit<S['ModelSdpReview'], 'options'> & {
  options: null | SdpOptionRow[];
};

/** The decoded Phase-1+2 model envelope (the SPA narrows on the string `kind`). */
export interface ArtifactModelEnvelope {
  kind: ArtifactKindFull;
  model?:
    | MissionStatement
    | Glossary
    | ScrubbedRequirements
    | Volatilities
    | CoreUseCases
    | System
    | OperationalConcepts
    | StandardCheck
    | PlanningAssumptionsModel
    | ActivityListModel
    | NetworkModel
    | SolutionModel
    | RiskModelModel
    | SdpReviewModel;
}

/** The decoded Phase-2 model envelope. */
export interface ProjectArtifactModelEnvelope {
  kind: ProjectArtifactKind;
  model?:
    | PlanningAssumptionsModel
    | ActivityListModel
    | NetworkModel
    | SolutionModel
    | RiskModelModel
    | SdpReviewModel;
}

// ---------------------------------------------------------------------------
// Phase-1 (System Design) wire-string enums.
// ---------------------------------------------------------------------------

export type ArtifactKind =
  | 'mission'
  | 'glossary'
  | 'scrubbedRequirements'
  | 'volatilities'
  | 'coreUseCases'
  | 'system'
  | 'operationalConcepts'
  | 'standardCheck';

export type ArtifactKindFull =
  | ArtifactKind
  | 'planningAssumptions'
  | 'activityList'
  | 'network'
  | 'normalSolution'
  | 'subcriticalSolution'
  | 'compressedSolution'
  | 'decompressedSolution'
  | 'riskModel'
  | 'sdpReview';

export type ReviewDecision = 'approve' | 'reject' | 'withdraw';

export type SessionStage =
  | 'drafting'
  | 'awaitingReview'
  | 'redrafting'
  | 'committed'
  | 'withdrawn'
  | 'refused'
  | 'draftFailed'
  | 'unknown';

export type Severity = 'info' | 'warning' | 'error';

/** engine.Finding — one machine-checkable validation rule violation. */
export interface Finding {
  ruleId: string;
  severity: Severity;
  message: string;
  location?: { ordinal: number; section: string };
}

/**
 * The Design Health read-model (GetDesignHealth) — the render-on-read step-8 join
 * (Wave-2 reshape 3): the ~40 live methodcheck findings (recomputed each read, never
 * committed), the committed waivers + attestations relocated onto their host
 * artifacts, and the head-state revision the health was evaluated against (a value
 * older than the project's current version signals the checks are stale — drift).
 */
export interface DesignHealth {
  findings: Finding[];
  waivers: CheckItem[];
  attestations: CheckItem[];
  evaluatedAtRevision: number;
}

/**
 * A JSONPath-anchored "send back" comment. `anchorText` is the client-supplied
 * snapshot of the anchored item's RENDERED text at post time — the durable review
 * ledger stores it so a later reader (or a redraft that moved the item) still sees
 * what the reviewer was pointing at. Free-form (unanchored) feedback rides the
 * reject `feedback.notes`, never this array, so anchored entries always carry both
 * a jsonPath and a non-empty anchorText.
 */
export interface AnchoredComment {
  jsonPath: string;
  text: string;
  anchorText: string;
  /**
   * The durable review-ledger thread this entry answers. REQUIRED on the wire
   * (presence-only, per the contract-strictness doctrine): empty string means
   * "open a new thread", a non-empty id means "reply to this existing thread".
   */
  replyTo: string;
}

/**
 * Server review-ledger thread status. Derived, not set directly: a thread is
 * `answered` iff its LAST utterance is agent-authored and `open` otherwise, so a
 * queued human reply re-opens it by itself. `resolved` is the one sticky value —
 * only the reviewer sets it, and it is what the old `waive` verb became.
 *
 * The legacy wire values `addressed`/`waived` map onto `answered`/`resolved` in
 * {@link mapReviewComment}'s normalizer; nothing in the app speaks them.
 */
export type ReviewCommentStatus = 'open' | 'answered' | 'resolved';

/**
 * Review-ledger comment type (question-comments, 2026-07-05). A `changeRequest` must be
 * addressed (redraft) or waived before approve; a `question` is a non-blocking ask routed
 * to an `addressee` and answered in place. The wire empty string maps to `changeRequest`
 * (migration-safe default for every legacy entry).
 */
export type ReviewCommentType = 'changeRequest' | 'question';

/** The role a question is addressed to. Empty for change-requests. */
export type ReviewCommentAddressee = 'pm' | 'architect' | '';

/**
 * One reply utterance appended to a durable review-ledger thread — either side,
 * human or agent. The server derives a thread's status from the LAST utterance:
 * `answered` iff it is agent-authored, `open` otherwise.
 */
export interface ReviewCommentReply {
  id: string;
  authorRole: string;
  text: string;
  at: string;
}

/**
 * One durable review-thread entry as the server exposes it on the session view.
 * Distinct from the client-side pending {@link AnchoredComment}: these have been
 * committed to the ledger, carry an author role + round, a lifecycle `status`, and
 * a `replies` list (the thread body past the root comment).
 */
export interface ReviewCommentView {
  id: string;
  /** JSONPath into the typed model this entry anchors to (empty for free-form). */
  anchor: string;
  /** Snapshot of the anchored item's rendered text at post time (empty for free-form). */
  anchorText: string;
  text: string;
  authorRole: string;
  round: number;
  status: ReviewCommentStatus;
  /** The reply utterances appended to this thread, oldest first. */
  replies: ReviewCommentReply[];
  /** True when a thread the server had marked `answered` received a new human reply. */
  reopened: boolean;
  /** Change-request (default) or a non-blocking question (question-comments). */
  type: ReviewCommentType;
  /** For a question, the role it is addressed to; empty for change-requests. */
  addressee: ReviewCommentAddressee;
}

export interface ResearchSource {
  title: string;
  content: string;
}

export interface ResearchInput {
  sources: ResearchSource[];
}

/** ArtifactStage ordinal (head-state slot stage): re-derived from the generated
 *  ARTIFACT_STAGE_GO_VARNAMES table's index range (currently 0..4) rather than
 *  hand-pinned, so a Go ArtifactStage member add/remove changes this union too. */
export type ArtifactStageOrdinal = TupleIndices<typeof ARTIFACT_STAGE_GO_VARNAMES>;

/** One artifact slot of the head-state. */
export interface ArtifactSlotView {
  kind: ArtifactKindFull;
  stage: ArtifactStageOrdinal;
  model: ArtifactModelEnvelope;
  notes?: string;
  /**
   * How many times this slot has been committed. 1 on first commit; > 1 once it
   * has been amended (each -amend-N cycle re-commits, bumping the count). Absent
   * on never-committed slots.
   */
  revisions?: number;
  /**
   * True when an upstream basis this slot depends on has since changed, so the
   * committed content may no longer reconcile with it. Advisory only — never
   * blocks. Cleared by re-committing (amend / reconcile).
   */
  staleBasis?: boolean;
  /**
   * Optional human name of the upstream slot whose amendment made this one stale
   * (e.g. "Architecture"). Forward-compatible: the server may not populate it yet
   * (omitempty). When present the stale popover names the cause; when absent the
   * generic copy is shown. (PM-P1-2.)
   */
  staleCause?: string;
  /**
   * The same cause, structured (wire `staleBasisCause.upstreamKind` /
   * `.upstreamRevision`) — for a surface that names the slot in its own words
   * (the graph's M0 gate: "the activity list (revision 3)"). Absent together
   * with `staleCause`.
   */
  staleCauseKind?: string;
  staleCauseRevision?: number;
  /**
   * Commit provenance for a committed slot (PM-P2-4): who committed / when / which rail
   * drafted it. Absent on never-committed slots and on slots committed before provenance
   * was recorded (no back-fill). Each field is independently optional.
   */
  provenance?: ArtifactProvenance;
}

/** Commit provenance for a committed artifact slot (PM-P2-4). */
export interface ArtifactProvenance {
  /** RFC3339 instant the commit landed. */
  committedAt?: string;
  /** Human label for the identity that approved the commit. */
  approvedBy?: string;
  /** Human label for the drafting agent/rail. */
  draftedBy?: string;
}

export type ProjectPhase = 'systemDesign' | 'projectDesign' | 'construction' | 'unknown';

/** One catalog row for the landing grid. */
export interface ProjectSummary {
  projectId: string;
  name: string;
  owner: string;
  phase: ProjectPhase;
  committedCount: number;
  totalCount: number;
  updatedAt: string;
  /**
   * The derived "Operating" presentation state (Task 14, finish-construction):
   * true once every construction activity has reached Done + Integrated (the
   * server's isConstructionComplete, mirrored by contracts/operating.ts's
   * deriveOperating). Absent (never false) — mirrors the wire field's own
   * omitempty convention. Presentation-only: `phase` itself stays `construction`;
   * render sites (ProjectCard, AppShell, ProjectMenu) apply an "Operating" label
   * override on top of it rather than a new ProjectPhase member.
   */
  constructionComplete?: boolean;
}

/** The full typed head-state of one project. */
export interface ProjectState {
  projectId: string;
  name: string;
  owner: string;
  phase: ProjectPhase;
  version: number;
  research: ResearchInput;
  slots: ArtifactSlotView[];
}

/**
 * The DERIVED view of one design artifact's slot — the ONE session type for all seventeen
 * artifact kinds (stage 4b2 Task 5). It is not a live session: the stage is projected from
 * the slot's own durable review status, so it can only ever be `committed`, `withdrawn` or
 * `draftFailed`. A MID-WALK activity reports its SLOT's stage here; the live view is
 * ConstructionSessionState, which is a different subject with a different lifetime and does
 * NOT fold in.
 *
 * It replaces ProjectSessionStateView, which was this same shape minus two optional members,
 * carrying a nine-member stage enum whose only structural difference — `assemblingSdp` — was
 * emitted by a workflow stage 4b1 deleted. There is no discriminator, because the artifact
 * kind is already a field here and nothing branches on the phase.
 */
/**
 * The derived design-artifact session view: a projection of one durable ArtifactSlot, and
 * everything it can honestly carry.
 *
 * EIGHT MEMBERS WERE REMOVED at stage 4b2 — activeRole, activeStep, round, findings,
 * stageName, failureRunUrl, runUrl and critique. They were declared here, decoded in
 * wire.ts and read by SystemDesignView and GatePanel, and NOTHING in the server could set
 * any of them: their producer was the live per-kind co-author workflow that 4b1 deleted.
 * The UI paths that read them therefore never rendered, so their deletion removes dead
 * code and not a feature. If a live design session comes back it brings its own producer,
 * and the fields with it.
 */
export interface DesignArtifactSessionView {
  projectId: string;
  artifactKind: ArtifactKind;
  /** Integer SessionStage ordinal on the inner view; the SPA reads the outer string stage. */
  stage: number;
  draft: ArtifactModelEnvelope;
  failureReason?: string;
  /** The durable review-ledger thread for this slot (open/addressed/waived entries). */
  reviewThread?: ReviewCommentView[];
}

/** The Phase-1 session-state poll result (outer string stage drives the machine). */
export interface SessionStateResponse {
  projectId: string;
  artifactKind: ArtifactKind;
  stage: SessionStage;
  view: DesignArtifactSessionView;
}

export interface PhaseAdvanceResponse {
  advanced: boolean;
  missingArtifacts: ArtifactKind[];
}

export interface SessionRefResponse {
  sessionRef: string;
}

export interface ErrorResponse {
  error: string;
  code: string;
}

/** Optional rationale woven into a reject/withdraw decision. */
export interface ReviewDecisionDetail {
  feedback?: string;
  comments?: AnchoredComment[];
}

// The Phase-1 ordered kind list + per-kind title used to live here as
// PHASE1_ARTIFACTS/ARTIFACT_LABELS. Consolidated (appgen step4-task5) into
// methodMetadata.ts's PHASE1_ORDER + METHOD_METADATA[kind].title — the single
// hand-authored source for artifact display metadata across both phases.

export const REVIEWABLE_STAGE: SessionStage = 'awaitingReview';

export const TERMINAL_STAGES: readonly SessionStage[] = [
  'committed',
  'withdrawn',
  'refused',
  'draftFailed',
];

// ---------------------------------------------------------------------------
// Phase-2 (Project Design) wire-string enums.
// ---------------------------------------------------------------------------

export type ProjectArtifactKind =
  | 'planningAssumptions'
  | 'activityList'
  | 'network'
  | 'normalSolution'
  | 'decompressedSolution'
  | 'subcriticalSolution'
  | 'compressedSolution'
  | 'riskModel'
  | 'sdpReview';

export type SDPDecision = 'commit' | 'rejectAll';

/** Optional rationale woven into an SDP decision. */
export interface SDPDecisionDetail {
  optionId?: string;
  feedback?: string;
}

// ProjectSessionStateView / ProjectSessionState / ProjectSessionStage are DELETED (stage 4b2
// Task 5). The server answers every artifact kind on the ONE `session` member now, so the
// Phase-2 half reads SessionStateResponse + DesignArtifactSessionView like the Phase-1 half.

export interface ProjectPhaseAdvanceResponse {
  advanced: boolean;
  missingArtifacts: ProjectArtifactKind[];
}

// PHASE2_DRAFTABLE_ARTIFACTS/PROJECT_ARTIFACT_LABELS used to live here.
// Consolidated (appgen step4-task5) into methodMetadata.ts's PHASE2_ORDER +
// METHOD_METADATA[kind].title; the sdpReview-is-assembled-not-drafted distinction
// is handled inline where it matters (ProjectDesignExperience's `isSdpStep`).

export const SDP_REVIEW_KIND: ProjectArtifactKind = 'sdpReview';

/** Human-readable labels for the four solution options, keyed by slot kind. */
export const SOLUTION_LABELS: Partial<Record<ProjectArtifactKind, string>> = {
  normalSolution: 'Normal',
  decompressedSolution: 'Decompressed-normal',
  subcriticalSolution: 'Subcritical',
  compressedSolution: 'Compressed',
};

// ---------------------------------------------------------------------------
// Git head-state (C-CW-GIT) — the GIT-FORWARD per-activity row.
// `prNumber`/`prUrl` are SERVER-side read-time projections (the SPA never builds
// the url). CI status NEVER gates any Approve control — it only displays.
// ---------------------------------------------------------------------------

export type CiStatus = 'in_progress' | 'failed' | 'success';

export interface GitRow {
  branchName: string;
  prNumber?: number;
  prUrl?: string;
  ciStatus: CiStatus;
  crLabel?: string;
  isRevert?: boolean;
  updatedAt: string;
}

export type GitRows = Record<string, GitRow>;

// ---------------------------------------------------------------------------
// Construction head-state (rides the project read, keyed by ActivityID).
// ---------------------------------------------------------------------------

/**
 * A built-surface record the FrontendArtifactView renders (`ui-design` concept /
 * `ui-code` route). No server record carries one since dct4 deleted the construction
 * row's `produced` list (it never had a production writer); the type stays with the
 * renderer that consumes it.
 */
export interface ProducedArtifactRow {
  kind: string;
  title: string;
  source: string;
  produced: boolean;
  note: string;
}

/**
 * The three testing (N-*) variants that still exist. `plan` (the system test
 * plan) and `systemTest` (system testing) were retired on 2026-10-02 (deterministic component
 * testing, spec §7): every component's own testing task carries its scenario
 * plan and run now, so a testing row that arrives without a variant has no
 * lifecycle rather than a plan one.
 */
export type TestingVariantName = 'harness' | 'perf' | 'qaProcess' | 'acceptancePlan' | 'acceptance';

/**
 * The per-activity build-status row state (ProjectActivityBuildStatus, kebab-cased
 * — see enumMappings.buildStatusRowFromOrdinal). `failed` is TERMINAL: the pump
 * durably gave up on the activity and recorded a FailureReason on head-state so the
 * operator sees it in the console rather than in a log nobody reads.
 */
export type ActivityBuildStatusRow = 'integrated' | 'in-review' | 'in-construction' | 'failed';

/** How a task-attempt (or the row's WorstOrigin roll-up) record came to exist.
 *  '' on the wire means synthesized — see mapOrigin in wire.ts. */
export type RecordOriginRow = 'synthesized' | 'backfilled' | 'observed';

export interface AttemptProvenanceRow {
  origin: RecordOriginRow;
  generator?: string;
  generatedAt?: string;
  basis?: string;
}

export interface EvidenceRefRow {
  kind: '' | 'episode' | 'artifact' | 'contract' | 'git';
  ref: string;
}

/** One execution of one Figure A-1 task. */
export interface TaskAttemptRow {
  attemptId: string;
  task: string;
  phase: string;
  attempt: number;
  actor?: string;
  startedAt?: string;
  endedAt?: string;
  outcome: '' | 'passed' | 'rejected' | 'failed' | 'skipped';
  evidence: EvidenceRefRow;
  provenance: AttemptProvenanceRow;
}

/** One App-A lifecycle phase with its Table A-1 weight and binary exit state. */
export interface PhaseRow {
  phase: string;
  weight: number;
  label: string;
  completed: boolean;
  completedAt?: string;
}

export interface ConstructionRow {
  activityId: string;
  /**
   * Absent when `classified` is false: the server could not derive a type for
   * this activity (Type/Kind/Variant are left at their zero value on the wire)
   * and refuses to guess. Rendering a fabricated kind for an unclassified row
   * would launder a "no answer" into a plausible-but-wrong lifecycle.
   */
  kind?:
    | 'service'
    | 'frontend'
    | 'testing'
    | 'deployment'
    | 'documentation'
    | 'uiDesign'
    | 'integration'
    | 'machineClient'
    // The three design types at the head of the plan (spec 2026-09-20 §5.1). The
    // design prefix is derived, classified, committed and backfilled onto
    // construction rows same as any other activity (server: ClassifyActivity /
    // isDesignActivity); the construction pump still refuses it for dispatch —
    // stage 4's DeliveryManager is what runs a design activity's slash command.
    | 'requirements'
    | 'architecture'
    | 'projectDesign'
    // The use-case acceptance milestone (M-ACCEPT, Amendment C): a zero-effort node whose one
    // work task is a venue job; its lifecycle key is milestone:<variant>.
    | 'milestone';
  /** Testing sub-type; present only when kind === 'testing'. */
  variant?: TestingVariantName;
  /**
   * Absent when `classified` is false, same as `kind`: `ActivityBuildStatus(0)`
   * is the real, named state `BuildInConstruction` — not serialized with
   * `omitempty` — so an unclassified row's zero value is indistinguishable from
   * a genuinely-started build unless this is gated the same way.
   *
   * ALSO absent when `hasBuildEvidence` is false. The server resolves a row's
   * coarse status from its phase completions, and twenty committed rows have
   * neither stored phases nor an attempt ledger — nothing resolves, so the same
   * zero value surfaces and says "In construction" about work that has not
   * begun. `classified` is TRUE on those rows: we know exactly what they are.
   * Consumers must therefore branch on BOTH flags — an absent status with
   * `classified === false` is "we do not know what this is", while an absent
   * status with `classified === true` is "we know what it is and have no
   * evidence about its progress". Collapsing the two into `'unclassified'`
   * would be the second conflation this rewrite exists to prevent; per spec
   * §7.2 the no-evidence state gets no chip at all.
   */
  status?: ActivityBuildStatusRow;
  /**
   * The activity's current Figure A-1 lifecycle phase (server: CurrentPhase).
   * Absent when `classified` is false, same as `kind`/`status` — the server
   * has no basis to report a current phase for a row it could not classify.
   */
  currentLifecyclePhase?: string;
  /**
   * Why the activity terminally failed. Present only on a `failed` row — every
   * non-failed row carries the zero-value `unknown` reason on the wire, which
   * mapConstructionRow drops.
   */
  failureReason?: FailureReason;
  /** Human-readable detail naming the failure and its repair; absent when empty. */
  failureDetail?: string;
  /** The Table A-1 lifecycle phases and their binary exit state, in Method order. */
  phases: PhaseRow[];
  /** The Figure A-1 task-attempt ledger for this activity. */
  attempts: TaskAttemptRow[];
  /** Whether the server was able to classify this activity's type at all. */
  classified: boolean;
  /**
   * Whether the server resolved ANY lifecycle-phase completions for this row —
   * i.e. whether it had stored phases or an attempt ledger to resolve from.
   *
   * `false` means no record of progress exists, which is NOT the same as "not
   * classified" and NOT the same as "not started" (a real, known state nothing
   * records here either). It is what gates `status` above; it is exposed rather
   * than left implicit so a consumer reads the reason directly instead of
   * re-deriving it from an absent field.
   */
  hasBuildEvidence: boolean;
  /**
   * Whether a stored `.activityExecution` head-state row backs this row at all
   * (server: Recorded). `false` is a PLANNED-NO-RECORD row: the committed activity
   * list names the activity and nothing has been recorded for it yet, so it carries
   * no attempts, no evidence and no `worstOrigin`. The one explicit signal — read it
   * rather than re-deriving "was anything recorded?" from empty fields.
   */
  recorded: boolean;
  /**
   * When the construction pump dispatched this activity (server: StartedAt, written
   * by OpenActivity) and when it finished it (CompletedAt). Absent when the
   * pump never wrote them — every backfilled row, every planned-no-record row, and
   * any row outside the git profile, which records no start. Between the two, a
   * per-activity workflow can exist, which is where the TASKS lens probes for a
   * human-awaiting stage (Stage C).
   */
  startedAt?: string;
  completedAt?: string;
  /**
   * The least-trustworthy provenance origin across this row's attempt ledger.
   *
   * Absent when `attempts` is empty, for the same reason as `kind`/`status`: the
   * server's roll-up seeds an empty ledger to `observed` (correct as an aggregate —
   * nothing was derived from anything unknown) and the wire field is required, so a
   * row about which NOTHING is recorded arrives stamped "observed". Read alone that
   * renders as "recorded". Every row nothing has been attempted on (each
   * planned-no-record row among them) has an empty ledger, so the stamp is
   * dropped here rather than audited at every consumer.
   */
  worstOrigin?: RecordOriginRow;
  /**
   * The Method layer this activity is drawn in for the layer-stack projection
   * (server: LayerForActivity) — the layer of the one component the activity
   * builds, looked up through its `componentId`. Every derived activity is 1:1
   * with a component or project-wide (N-QA, N-PERF, …); a project-wide activity
   * builds no component, draws in the side band, and carries no layer. Absent
   * when the server drew no layer for this row; see `layerBand`.
   */
  layer?: Layer;
  /**
   * Which band the row renders in: the layered Method stack (Clients/Managers/
   * Engines/ResourceAccess/Resources) when `'layered'`, or the cross-cutting
   * project-wide side band beside it when `'projectWide'` — never both.
   */
  layerBand?: 'layered' | 'projectWide';
  /**
   * Present iff the row is INTEGRATION-PENDING (server: pendingResume, architect (D)):
   * no construction pump wrote it, yet its attempt ledger holds some lifecycle phases
   * complete and others not. Nothing is running it and nothing is reviewing it, so it
   * is NOT in flight, whatever its coarse `status` says (the server leaves that alone
   * because EV and percent-complete read it). Absent on every other row.
   */
  pendingResume?: PendingResumeRow;
  /**
   * How many of the activity's operator notes no agent dispatch has carried yet
   * (server: operatorNotes without a deliveredToAttemptId, skip notes excluded — a
   * skip note is never delivered). Absent when there are none, like every other
   * zero-valued field here (wire.ts pendingOperatorNoteCount).
   */
  pendingOperatorNotes?: number;
}

/** Why one dependency of an integration-pending row is unsatisfied (server:
 *  PendingDependency.reason). */
export type PendingDependencyReason =
  | 'notBuilt'
  | 'builtNotIntegrated'
  | 'milestoneNotReached'
  | 'unresolved';

export interface PendingDependencyRow {
  /** The dependency as the network authors it: an activity or a milestone id. */
  id: string;
  reason: PendingDependencyReason;
}

export interface PendingResumeRow {
  /** The first lifecycle phase the pump would run (wire name, e.g. `integration`). */
  fromPhase: string;
  /** The unsatisfied direct dependencies, in authored order; empty = next in line. */
  waitsOn: PendingDependencyRow[];
}

export type ConstructionRows = Record<string, ConstructionRow>;

export interface EvCurves {
  weeks: number[];
  earned: number[];
  planned: number[];
  spi: number;
}

// EvPoint is one recorded weekly earned-value observation (ground truth), as
// captured by the-method-project-tracking into .constructionProgress.points.
// Distinct from EvCurves, which is the estimator-derived projection.
export interface EvPoint {
  week: number;
  earnedPct: number;
  plannedPct: number;
  note: string;
  acPct?: number;
}

export interface ConstructionProgress {
  week: number;
  totalWeeks: number;
  handOffModel: string;
  supervisionCap: number;
  ev: EvCurves;
  points?: EvPoint[];
}

// ---------------------------------------------------------------------------
// Episodes — the capture-seam read model (SP1). One episode is one auditable
// AI-worker operation (design draft, construction dispatch, review, rework,
// answer). ConstructionEpisodeRecordView / ProjectDesignEpisodeRecordView /
// SystemDesignEpisodeRecordView are byte-identical on the wire (see wire.ts's
// mapEpisodeRecordView) — this is the ONE app-facing shape all three map onto.
// ---------------------------------------------------------------------------

/** EpisodeKind / EpisodeOutcome app strings, sourced mechanically from
 *  enums.gen.ts (unverified — new/unwired enum, no hand table to check
 *  against). Re-exported here so episode-domain consumers pull one import. */
export type { EpisodeKind, EpisodeOutcome, ProjectRunState } from './enums.gen';

export interface EpisodeUsage {
  in: number;
  out: number;
  cacheRead: number;
  cacheCreate: number;
}

/** workflow -> activity -> episode lineage (the first three levels of the
 *  lineage tree; subagentSpans on EpisodeRecordView carry the fourth). */
export interface EpisodeLineage {
  workflowId: string;
  runId: string;
  activityId?: string;
}

/** One subagent dispatch ("Agent" tool) span within the episode. */
export interface SubagentSpan {
  toolUseId: string;
  startedAt?: string;
  endedAt?: string;
}

export interface EpisodeRecordView {
  episodeId: string;
  kind: EpisodeKind;
  /** The activityId (construction) or artifact-kind slug (design) this episode acted on. */
  targetRef: string;
  lineage?: EpisodeLineage;
  outcome: EpisodeOutcome;
  /** Only meaningful when outcome === 'gap' — why no episode ran. */
  gapReason?: string;
  model?: string;
  workerClass?: string;
  /** Terminal usage — MAIN-LOOP turns only; subagent tokens appear in neither
   *  this nor streamedUsage (fixture-proven, ledgered — see useDeliveryQueries.ts). */
  usage: EpisodeUsage;
  streamedUsage?: EpisodeUsage;
  /** Per-tool call counts, already excluding subagent-parented calls. The
   *  subagent dispatch tool itself is named "Agent". */
  toolCallCounts?: Record<string, number>;
  subagentSpans?: SubagentSpan[];
  numTurns?: number;
  costUsd?: number;
  startedAt: string;
  endedAt: string;
  tracePath?: string;
}

export interface TimelineEvent {
  seq: number;
  eventType: string;
  /**
   * `*json.RawMessage` on the wire (the OAS represents it as `null`-typed since
   * Go's custom RawMessage has no OAS shape). CORRECTED 2026-08-02 review (C1):
   * this is a JSON OBJECT embedded verbatim in the parent JSON when present —
   * e.g. `{"seq":1,"eventType":"assistant","raw":{"type":"assistant",...}}` —
   * NEVER a JSON-encoded string; `omitempty` means it is simply absent when
   * there is no payload. Typed `unknown` (no assumed shape) rather than
   * `string | null`; see contracts/wire.ts's `mapTimelineEvent` doc comment and
   * utilities/episodeRawEvent.ts's `parseRawEvent`, which accepts either an
   * object (the real wire shape) or, defensively, a string.
   */
  raw?: unknown;
}

export interface EpisodeTimeline {
  record: EpisodeRecordView;
  events: TimelineEvent[];
}

// ---------------------------------------------------------------------------
// Service Contracts — per-component map riding the project read.
// ---------------------------------------------------------------------------

export interface ContractParty {
  name: string;
  layer: string;
  how?: string;
}

export interface GoField {
  name: string;
  type: string;
  note?: string;
}

export interface ContractStruct {
  name: string;
  fields: GoField[];
}

export interface ContractOp {
  signature: string;
  stereotype: string;
  note?: string;
  inputs?: ContractStruct[];
  outputs?: ContractStruct[];
}

export interface ContractRevision {
  rev: string;
  at: string;
  by: string;
  byActivity?: string;
  summary?: string;
}

export interface ServiceContract {
  component: string;
  layer: string;
  stereotype?: string;
  volatility?: string;
  status?: string;
  inbound?: ContractParty[];
  outbound?: ContractParty[];
  ops?: ContractOp[];
  dataContracts?: string[];
  errorModel?: string;
  idempotency?: string;
  revisions?: ContractRevision[];
}

export type ServiceContracts = Record<string, ServiceContract>;

/**
 * The committed review-gate policy for a project: which (activityType, phase)
 * pairs require a human approval signal before the construction loop advances.
 * Keyed by ActivityType wire name ("service" | "frontend" | "testing") → list
 * of canonical ActivityMethodPhase strings ("detailed_design", "integration",
 * "test_plan", etc.). Absent from the read when no policy has been configured.
 */
/** The three server-validated review-policy presets (SetReviewPolicy rejects anything else). */
export type ReviewPreset = 'vibes' | 'checkpoints' | 'full';

export interface ReviewPolicyView {
  gatedPhasesByType: Record<string, string[]>;
  /**
   * The committed review-policy preset ("vibes" | "checkpoints" | "full") —
   * the sophistication dial the home page's ReviewPolicyControl sets via the
   * construction SetReviewPolicy op. Absent on projects that predate presets.
   */
  preset?: string;
}

// ---------------------------------------------------------------------------
// Deterministic component testing (spec §3, §6): the per-component scenario
// plan and the testing task's run. Field names match the generated
// `Delivery*View` schemas; the mappers in wire.ts only normalize the wire's
// `null` arrays to empty ones.
// ---------------------------------------------------------------------------

/**
 * One argument of a lowered call, a closed sum switched on `kind` (a new variant fails the typecheck
 * at every `assertNever`): a literal written out (`value`, as text), or a ref read from an earlier
 * result (`ref`, as the plan form names it: `s1.result.listId`, `setup1.result.id`…).
 */
export type ArgView =
  | { kind: 'literal'; name: string; value: string }
  | { kind: 'ref'; name: string; ref: string };

/**
 * The expected outcome of a step or probe, a closed sum switched on `kind` (a new variant fails the
 * typecheck at every `assertNever`): the operation returns a result containing `value` (JSON text),
 * fails with the error `code` ('' while the contract declares no error model), or succeeds (a void
 * operation returns without error).
 */
export type ExpectView =
  | { kind: 'returns'; value: string }
  | { kind: 'fails'; code: string }
  | { kind: 'succeeds' };

/**
 * The probe a step's effect chooses, read after the step. A differential probe is also read before
 * the step, and the step fails as vacuous when its expectation already held then.
 */
export interface ProbeView {
  component: string;
  operation: string;
  /** The principal key it runs as; '' when the probed component carries none. */
  as: string;
  inputs: ArgView[];
  expect: ExpectView;
  differential: boolean;
}

/** One gesture of a browser step, in the UI dialect's words. */
export interface UIGestureView {
  /** The UI action kind, a closed enum (switch it with `assertNever`). */
  action: UIActionKind;
  /** The UI-design element (`element[nth]`); a navigate's route. */
  target: string;
  /** What it types, presses or selects; '' when none. */
  value: string;
}

/** One thing the user is shown after a browser step's gesture. */
export interface UIObservationView {
  /** The UI observable kind, a closed enum (switch it with `assertNever`). */
  observable: UIObservableKind;
  /** The UI-design element (`element[nth]`); '' for a url. */
  target: string;
  /** The text, value, count or url it must show; '' when none. */
  value: string;
  /** Asserted right after the gesture: the step's own answer to the asker. */
  immediate: boolean;
  /**
   * Part of the step's final page, re-asserted once the step's calls have completed. Absent when
   * the step's replies carry no stage: the lowering marks none, which is not the same as false.
   */
  final?: boolean;
}

/** A browser step's gestures and what the user is shown. */
export interface LoweredUIView {
  actions: UIGestureView[];
  observations: UIObservationView[];
}

/**
 * One projected stimulus as the generator lowers the committed fill: concrete inputs, the expected
 * outcome (absent on a browser step, which states none), the effect probes, a browser step's gesture.
 */
export interface LoweredStepView {
  seq: number;
  operation: string;
  /** The principal key the step runs as; '' for none. */
  principal: string;
  inputs: ArgView[];
  expect?: ExpectView;
  probes: ProbeView[];
  ui?: LoweredUIView;
}

/** One setup call made before the first step: a free one of the fill, or a Precondition's mint. */
export interface LoweredCallView {
  component: string;
  operation: string;
  /** The principal or extra-subject key the call runs as; '' for none. */
  as: string;
  inputs: ArgView[];
  expect: ExpectView;
}

/**
 * One environment step, taken after the setup and before the first step, a closed sum switched on
 * `kind`: the test clock moves on, or a dependency's operation fails with `code` (the next call, or
 * every call from then on when `every` is set: sticky).
 */
export type EnvStepView =
  | { kind: 'advanceClock'; duration: string }
  | { kind: 'failNext'; component: string; operation: string; code: string; every: boolean };

/**
 * Why the platform does not run a scenario (the engineer never writes a skip), a closed sum switched
 * on `kind`: it waits on the activity that builds a component it calls; the harness has no host for
 * its surface; or the committed fill leaves holes unanswered (`reason` is the platform's bounded one,
 * testplan.Incomplete.Reason).
 */
export type DerivedSkipView =
  | { kind: 'waitsOn'; blocking: string; component: string }
  | { kind: 'noHost'; capability: string; surface: string }
  | { kind: 'incomplete'; holes: string[]; reason: string };

/** One projected scenario's plan as the generator lowers the committed fill (test-plan redesign §8). */
export interface LoweredScenarioView {
  /** The route a browser scenario opens before its first step; '' for any other contract. */
  entry: string;
  /** The principal key an acceptance variant's browser runs as; '' for any other scenario. */
  browser: string;
  setup: LoweredCallView[];
  env: EnvStepView[];
  steps: LoweredStepView[];
  skip?: DerivedSkipView;
}

/** A guard on the scenario's path through the activity diagram. */
export interface ScenarioGuardView {
  at: string;
  guard: string;
}

/** The input into the component at one stimulus: who calls which op, and how. */
export interface ScenarioInputView {
  kind: string;
  from: string;
  to: string;
  op: string;
  call: string;
  guard: string;
  /** The alternative callers when an alt group's calls into `to` collapse to
   *  this one stimulus (Amendment A4); empty for a single caller. */
  via: string[];
}

/** A reply on the path: the system tells actor `to` something at sendSignal `node`. */
export interface ScenarioReplyView {
  node: string;
  to: string;
  lane: string;
  /** No component call lies between the asking stimulus and this reply. */
  immediate: boolean;
}

export interface ScenarioStimulusView {
  seq: number;
  node: string;
  input: ScenarioInputView;
  replies: ScenarioReplyView[];
}

/**
 * One derived path of a use case as the product manager reads it at the core-use-cases
 * critique (FPC Task 2.14): the guards taken, the Client the actor's first stimulus enters
 * through and its surface (the door), the sendSignal labels the actor is shown
 * (verbatim), and the derivation's own defect codes (SCN-*). Derived on read; never stored.
 */
export interface PathCoverageView {
  scenario: string;
  guards: string[];
  door: CoverageDoorView;
  replies: string[];
  problems: string[];
}

/**
 * A coverage path's door, a closed sum switched on `kind` (a new variant fails the typecheck
 * at every `assertNever`): the Client the actor's first stimulus enters through with its
 * surface ('' when it states none); no Client at all (the finding the PM sends back); or not
 * yet judged because the architecture is not recorded (RUN-025), which is NOT a finding.
 */
export type CoverageDoorView =
  | { kind: 'client'; client: string; surface: string }
  | { kind: 'none' }
  | { kind: 'pendingArchitecture' };

export interface UseCaseCoverageRow {
  useCase: string;
  paths: PathCoverageView[];
}

/** The `useCaseCoverage` project view: per use case, per derived path. */
export interface UseCaseCoverageView {
  useCases: UseCaseCoverageRow[];
}

/**
 * One deterministic scenario projected onto a component
 * (framework-go/scenario.ForComponent): the stimuli into it, what is observed
 * after each, and its lowered plan when the test plan has a fill.
 */
export interface ScenarioView {
  id: string;
  useCase: string;
  title: string;
  path: string[];
  guards: ScenarioGuardView[];
  stimuli: ScenarioStimulusView[];
  lowered?: LoweredScenarioView;
}

/** One scenario's verdict in a run, from the venue's results.json (§6.1). */
export interface ScenarioResultView {
  scenario: string;
  /** 'pass' | 'fail' | 'skip' — a skip is not a pass (§3.1). */
  status: string;
  durationMs: number;
  /** Artifact paths; empty for a server component. */
  videoRef: string;
  traceRef: string;
}

/** The venue's run record for one testing task (§6.1). */
export interface TestRunView {
  /** venue run id (GH run id / local uuid). */
  id: string;
  activity: string;
  component: string;
  /** the construction revision tested. */
  revision: string;
  /** GH artifact name or local path. */
  artifact: string;
  startedAt?: string;
  endedAt?: string;
  scenarios: ScenarioResultView[];
}

/** One projected scenario joined with its result in a run (§6.4). */
export interface TestRunScenarioView {
  id: string;
  title: string;
  guards: ScenarioGuardView[];
  status: string;
  durationMs: number;
  videoRef: string;
  traceRef: string;
  /** Artifact path of the `go test -json` stream the output is filtered from. */
  outputRef: string;
}

/**
 * The testing task's run as the results panel renders it: the recorded run,
 * every projected scenario joined with its result, the projected ids with no
 * result (missing), the results with no projected scenario (unknown), whether
 * the venue artifact has expired, and how to address one of its files.
 */
export interface TestRunPanelView {
  run: TestRunView;
  scenarios: TestRunScenarioView[];
  missing: string[];
  unknown: string[];
  expired: boolean;
  /** The artifact the run's files live in (GH artifact name or local path). */
  artifact: string;
  /** The streaming file endpoint's URL for one artifact path (video, trace, output). */
  fileUrl: (path: string) => string;
  /**
   * Every contract the testing gate judges, the primary among them (spec R36),
   * each its own panel. Empty on a member of this list, and on a server that
   * predates the list.
   */
  testRuns: TestRunPanelMember[];
}

/** One judged contract's panel: a TestRunPanelView with no list of its own. */
export type TestRunPanelMember = Omit<TestRunPanelView, 'testRuns'>;

// --- The per-task AgentTaskSpec view (agent task spec §4.4) -----------------

/** One check a task must pass. The id is scenario:<contractKey>:<scenarioId>, rule:<scope> or command:<name>. */
export interface SpecCheckView {
  id: string;
  /** 'unknown' is a kind this app does not know; shown neutrally. */
  kind: 'rule' | 'command' | 'scenario' | 'unknown';
  title: string;
  /** What the check runs; members that do not apply to its kind are absent. */
  source: {
    rulePrefixes?: string[];
    /** Exact rule ids the check keeps (the plan families), beside any prefixes. */
    ruleIds?: string[];
    ruleSlot?: string;
    argv?: string[];
    dir?: string;
    scenario?: string;
    contract?: string;
    useCase?: string;
  };
  timeoutSec: number;
}

/** One check's verdict in a recorded CheckRun. */
export interface CheckResultView {
  checkId: string;
  kind: string;
  /** 'unknown' is a status this app does not know; it is never read as a pass. */
  status: 'pass' | 'fail' | 'skip' | 'timeout' | 'unknown';
  durationMs: number;
  outputRef?: string;
  traceRef?: string;
  videoRef?: string;
}

/** A recorded run of a task's checks. */
export interface CheckRunView {
  id: string;
  activity: string;
  task: string;
  /** The attempt id the run was stamped with (AIARCH_REVISION). */
  revision: string;
  /** The spec hash the run judged. */
  specHash: string;
  startedAt?: string;
  endedAt?: string;
  artifact: string;
  results: CheckResultView[];
}

/**
 * The computed spec of one task: what it is, which model and prompt seat it, the
 * tools it may call, where it may write and the checks it must pass. `checkRun`
 * is absent when the task never ran (or no run matches the requested revision):
 * the UI renders that as "not run", never as an error.
 */
export interface TaskSpecView {
  activity: string;
  task: string;
  identity: {
    kind: string;
    title: string;
    phase: string;
    command: string;
    agent: string;
    workerClass: string;
    artifactKind: string;
    exitCriterion: string;
    mode: string;
  };
  model: {
    id: string;
    source: 'projectOverride' | 'charter' | 'unknown';
    estimate: { tokensIn: number; tokensOut: number; usd: number };
  };
  prompt: { text: string; tokens: number; charter: string; skills: string[] };
  tools: { mcp: string[]; builtin: string[] };
  editScope: {
    components: { id: string; paths: string[] }[];
    extra: string[];
    stateOnly: boolean;
  };
  checks: SpecCheckView[];
  hash: string;
  checkRun?: CheckRunView;
  specChanged: boolean;
}

export interface DefectView {
  id: string;
  title: string;
  severity: string;
  note: string;
}

/** Project-level testing artifacts: every recorded run, and the defect log. */
export interface TestingStateView {
  testRuns: TestRunView[] | null;
  defects: DefectView[] | null;
}

/**
 * The project head-state as the SPA consumes it: the typed head-state PLUS the
 * per-activity git / construction maps + service contracts + construction progress.
 * All optional — omitted (honest-empty) when the project carries no such state.
 */
export type ProjectStateWithGit = ProjectState & {
  gitRows?: GitRows;
  constructionRows?: ConstructionRows;
  constructionProgress?: ConstructionProgress;
  serviceContracts?: ServiceContracts;
  /** Persisted review-gate policy — absent when no policy has been saved. */
  reviewPolicy?: ReviewPolicyView;
  /** Project-level testing artifacts — absent until an N-* activity produces output. */
  testingState?: TestingStateView;
  /**
   * The derived "Operating" presentation state (Task 14, finish-construction) —
   * the full-project-detail-view counterpart of ProjectSummary.constructionComplete,
   * computed the SAME way (contracts/operating.ts's deriveOperating) off the raw
   * per-activity construction head-state at the wire.ts boundary (mapProjectState),
   * so every full-detail render site (HomeBase, ConstructionConsole) shares one
   * precomputed answer. Absent (never false).
   */
  operating?: boolean;
  /**
   * Has construction started for this project — the server's answer (get-project's
   * constructionStarted), from stored pump-written state or an observed attempt;
   * reconstructed attempts never count. Always set by mapProjectState; optional only
   * so a hand-built fixture need not invent it. Decides Begin versus Resume.
   */
  constructionStarted?: boolean;
  /**
   * The operator's RECORDED construction pause (get-project's operatorPaused, B1.7).
   * While it holds, every pump honours it and Begin is refused, so the console offers
   * Resume in Begin's place. Optional only so a hand-built fixture need not invent it.
   */
  operatorPaused?: boolean;
  /** The reason the operator gave for the pause; absent when there is none. */
  pauseReason?: string;
  /**
   * The construction run state (get-project's runState): `halted` while the project's
   * construction pump is parked on a failed activity (FIX-003 — `pumpHalt` says which),
   * else `paused` while an operator's pause is recorded, else `running`. Resume is the one
   * way out of both. Optional only so a hand-built fixture need not invent it.
   */
  runState?: ProjectRunState;
  /** Why construction is halted, read from the pump; absent when it is not halted. */
  pumpHalt?: PumpHalt;
};

/** Why the construction pump halted (get-project's pumpHalt, FIX-003). */
export type PumpHalt = components['schemas']['DeliveryPumpHalt'];

/** Lookup helper — undefined for not-yet-branched activities (honest-empty). */
export function gitFor(
  project: ProjectStateWithGit | undefined,
  activityId: string
): GitRow | undefined {
  if (project?.gitRows === undefined || activityId.length === 0) return undefined;
  return project.gitRows[activityId];
}

// ---------------------------------------------------------------------------
// Construction session (Phase-3 superviseConstruction) app types.
// ---------------------------------------------------------------------------

export type ConstructionStage =
  | 'dispatching'
  | 'pipelineRunning'
  | 'reviewing'
  | 'awaitingTakeover'
  | 'awaitingApproval'
  | 'paused'
  | 'exited'
  | 'unknown';

export type PipelinePhase = 'pending' | 'running' | 'succeeded' | 'failed' | 'unknown';

export type OverrideKind = 'takeover' | 'retry' | 'skip' | 'reassign';

/** Phase-gate approval decision (maps to PhaseDecision iota: approve=1, sendBack=2). */
export type PhaseDecision = 'approve' | 'sendBack';

export interface ConstructionReviewer {
  role: string;
  perspective: string;
  referenceArtifact?: string;
  mayAmend: boolean;
}

export interface ConstructionReviewSet {
  reviewers?: ConstructionReviewer[];
}

export interface FlaggedVariance {
  projectId: string;
  activityId: string;
  summary: string;
}

/**
 * ONE task's live human gate. The session's gate facts are PLURAL since stage 4b3: they used
 * to be six flat members describing an ACTIVITY while the facts are per TASK, so on a fork
 * (a service activity holding detailed_design and test_plan at once) they could only ever
 * name whichever gate was entered last.
 */
export interface AwaitingTaskGate {
  /** The lifecycle task id, or "merge" for the local merge hold. */
  taskId: string;
  /**
   * The gate CLASS: the task's own id for a phase approval, "merge" for the merge hold,
   * "takeover" for an escalation. Not redundant with taskId — an escalation is keyed by the
   * task that escalated and waits at "takeover".
   */
  gate: string;
  reviewSet?: ConstructionReviewSet;
  /** Why there is no roster: the review engine refused. The gate itself still works. */
  reviewSetError?: string;
  /** When THIS occurrence of the gate began (ISO date-time): the gate-occurrence identity. */
  awaitingSince: string;
  /** When an escalation gives up (ISO date-time); absent for approval gates and the merge hold. */
  awaitingUntil?: string;
  /** This gate's send-back budget is spent: approve, or steer with an override. */
  redraftExhausted: boolean;
}

export interface ConstructionSessionView {
  projectId: string;
  activityId?: string;
  /** Integer ConstructionStage ordinal on the inner view. */
  stage: number;
  pipelinePhase?: number;
  variance?: FlaggedVariance;
  /** Every task awaiting a human right now, sorted by task id. Absent when none is. */
  awaitingTasks?: AwaitingTaskGate[];
  /** The current supervision attempt, 1-based (0 before the first). */
  attempt?: number;
  /** How many supervision attempts the activity gets. */
  attemptBudget?: number;
}

export interface ConstructionSessionState {
  projectId: string;
  activityId?: string;
  stage: ConstructionStage;
  pipelinePhase?: PipelinePhase;
  view: ConstructionSessionView;
}
