/**
 * Wire ↔ app mapping at the generated-client boundary.
 *
 * The openapi-fetch client returns the generated (Manager-namespaced,
 * PascalCase, integer-enum) wire types. Every API hook funnels its decoded `data`
 * through the "wire → app" mappers below to produce the SPA's stable app view
 * types (camelCase, lowerCamel string enums). The `{kind, model}` draft envelope
 * IS now typed on the wire (schema.ts's oneOf over the generated `Model*` shapes,
 * appgen step-4 RC1) — mapEnvelope still takes it in through a
 * structural `{kind: string; model?: unknown}` shape rather than the exact
 * generated union because the SAME two mappers serve several distinct generated
 * envelope schemas (session draft, slot view, …) whose `model` oneOf members
 * differ slightly; the single `as` cast at the end is the one place that trusts
 * the server's kind/model pairing (see the mapper bodies for why a kind-keyed
 * switch there wouldn't add real safety). The "app → wire" section at the bottom
 * holds the reverse ordinal encoders write-path hooks use to build request bodies.
 *
 * Every ordinal ↔ app-string table below is sourced from the generated
 * enums.gen.ts (derived from the OAS's x-enum-varnames) for the enums where that
 * derivation is mechanical. The 7 enums where it is NOT mechanical (a casing
 * convention or a deliberate product-decision collapse — see the per-block
 * comments there) instead come from src/contracts/enumMappings.ts, a thin hand
 * mapping layer keyed by the SAME generated varname union, so a Go const rename
 * still breaks tsc here rather than drifting silently.
 */
import type { components } from './schema';
import {
  ACTIVITY_TYPE_ORDINAL_TO_APP,
  ARTIFACT_KIND_APP_TO_ORDINAL,
  ARTIFACT_KIND_ORDINAL_TO_APP,
  ARTIFACT_STAGE_ORDINAL_TO_APP,
  CONSTRUCTION_STAGE_ORDINAL_TO_APP,
  DESIRED_STATE_REASON_APP_TO_ORDINAL,
  EPISODE_KIND_ORDINAL_TO_APP,
  type EpisodeKind,
  EPISODE_OUTCOME_ORDINAL_TO_APP,
  type EpisodeOutcome,
  FAILURE_REASON_ORDINAL_TO_APP,
  type FailureReason,
  OVERRIDE_KIND_APP_TO_ORDINAL,
  PATCH_KIND_APP_TO_ORDINAL,
  PHASE_DECISION_APP_TO_ORDINAL,
  PROJECT_PHASE_ORDINAL_TO_APP,
  REVIEW_DECISION_APP_TO_ORDINAL,
  SDP_DECISION_APP_TO_ORDINAL,
  SESSION_STAGE_ORDINAL_TO_APP,
  type ActivityType,
} from './enums.gen.ts';
import {
  buildStatusRowFromOrdinal,
  ciStatusFromOrdinal,
  pipelinePhaseFromOrdinal,
  runtimePhaseFromOrdinal,
  autoscalerModeFromOrdinal,
  testingVariantFromOrdinal,
} from './enumMappings.ts';
import { assertNever } from './exhaustive.ts';
import type {
  CoverageDoorView,
  ArtifactKind,
  ArtifactKindFull,
  ArtifactSlotView,
  CheckItem,
  ConstructionProgress,
  ConstructionRow,
  AwaitingTaskGate,
  ConstructionReviewSet,
  ConstructionSessionState,
  ConstructionStage,
  DesignHealth,
  EpisodeLineage,
  EpisodeRecordView,
  EpisodeTimeline,
  EpisodeUsage,
  EvPoint,
  Finding,
  GitRow,
  GitRows,
  OverrideKind,
  PhaseDecision,
  PhaseRow,
  ProjectArtifactKind,
  ProjectPhase,
  ProjectState,
  ProjectStateWithGit,
  ProjectSummary,
  ResearchInput,
  ReviewCommentAddressee,
  ReviewCommentStatus,
  ReviewCommentType,
  ReviewCommentReply,
  ReviewCommentView,
  ReviewDecision,
  SDPDecision,
  SessionStage,
  ServiceContract,
  ServiceContracts,
  SessionStateResponse,
  ConstructionRows,
  SubagentSpan,
  TaskAttemptRow,
  TimelineEvent,
} from './types';
import type { EvidenceRefRow, Layer, RecordOriginRow } from './types';
import type { PendingDependencyReason, PendingResumeRow } from './types';
import type {
  LoweredCallView,
  LoweredScenarioView,
  LoweredStepView,
  ProbeView,
  ArgView,
  DerivedSkipView,
  EnvStepView,
  LoweredUIView,
  ScenarioResultView,
  ScenarioView,
  ExpectView,
  TestRunPanelView,
  TestRunPanelMember,
  TaskSpecView,
  SpecCheckView,
  CheckResultView,
  CheckRunView,
  TestRunScenarioView,
  TestRunView,
  TestingStateView,
  UseCaseCoverageView,
} from './types';
import type { ArtifactModelEnvelope, Money, ProjectArtifactModelEnvelope } from './types';
import type { CostProjection, OperationsView } from './operationsTypes';
import { deriveOperating } from './operating.ts';
import { narrowProject } from './projectAdapters.ts';

type Schemas = components['schemas'];

// --- wire → app: ordinal readers (mechanical — sourced from enums.gen.ts) ---

/** ArtifactKind ordinal (0..16), shared Phase-1 + Phase-2 ordering. */
function artifactKindFullFromOrdinal(ordinal: number): ArtifactKindFull {
  return ARTIFACT_KIND_ORDINAL_TO_APP[ordinal] ?? 'mission';
}

/** Phase-1 narrowing — the same table, typed back to the Phase-1 union. */
export function systemArtifactKindFromOrdinal(ordinal: number): ArtifactKind {
  return artifactKindFullFromOrdinal(ordinal) as ArtifactKind;
}

/** Phase-2 narrowing — the same table, typed back to the Phase-2 union. */
export function projectArtifactKindFromOrdinal(ordinal: number): ProjectArtifactKind {
  return artifactKindFullFromOrdinal(ordinal) as ProjectArtifactKind;
}

function sessionStageFromOrdinal(ordinal: number): SessionStage {
  return SESSION_STAGE_ORDINAL_TO_APP[ordinal] ?? 'unknown';
}

function projectPhaseFromOrdinal(ordinal: number): ProjectPhase {
  return PROJECT_PHASE_ORDINAL_TO_APP[ordinal] ?? 'unknown';
}

function constructionStageFromOrdinal(ordinal: number): ConstructionStage {
  return CONSTRUCTION_STAGE_ORDINAL_TO_APP[ordinal] ?? 'unknown';
}

/** ProjectActivityType (0 service,1 frontend,2 testing,3 deployment,4 documentation,
 * 5 uiDesign,6 integration,7 requirements,8 architecture,9 projectDesign). */
function activityRowKindFromOrdinal(ordinal: number): ActivityType {
  return ACTIVITY_TYPE_ORDINAL_TO_APP[ordinal] ?? 'service';
}

/** DeliveryFailureReason (0 unknown,1 pipelineFailed,2 pipelineCancelled,
 * 3 pipelineTimedOut,4 varianceExhausted,5 escalationTimedOut,6 componentUnresolved,
 * 7 dependencyUnresolved,8 dependencyCycle). */
function failureReasonFromOrdinal(ordinal: number): FailureReason {
  return FAILURE_REASON_ORDINAL_TO_APP[ordinal] ?? 'unknown';
}

// --- shared -----------------------------------------------------------------

export function mapMoney(w: Schemas['OperationsMoney']): Money {
  return { minorUnits: w.MinorUnits, currency: w.Currency };
}

function mapFinding(w: Schemas['DeliveryFinding']): Finding {
  return {
    ruleId: w.ruleId,
    severity: w.severity,
    message: w.message,
    ...(w.location !== undefined
      ? { location: { ordinal: w.location.ordinal, section: w.location.section } }
      : {}),
  };
}

/** Wire CheckItem → app CheckItem (identical shape; status is the pass|waived|fail enum). */
function mapCheckItem(w: Schemas['DeliveryCheckItem']): CheckItem {
  return {
    section: w.section,
    guideline: w.guideline,
    status: w.status,
    justification: w.justification,
  };
}

/** The GetDesignHealth read-model → app DesignHealth (empty arrays serialize as [], never null). */
export function mapDesignHealth(w: Schemas['DeliveryDesignHealth']): DesignHealth {
  return {
    findings: w.findings.map(mapFinding),
    waivers: w.waivers.map(mapCheckItem),
    attestations: w.attestations.map(mapCheckItem),
    evaluatedAtRevision: w.evaluatedAtRevision,
  };
}

/** Normalize a wire review-status string into the app union (unknown → 'open'). */
function reviewStatus(s: string): ReviewCommentStatus {
  switch (s) {
    case 'answered':
      return 'answered';
    case 'resolved':
      return 'resolved';
    default:
      return 'open';
  }
}

/** Normalize the wire comment type (empty/legacy → 'changeRequest'). */
function reviewType(s: string): ReviewCommentType {
  return s === 'question' ? 'question' : 'changeRequest';
}

/** Normalize the wire addressee (only meaningful for questions). */
function reviewAddressee(s: string): ReviewCommentAddressee {
  return s === 'pm' || s === 'architect' ? s : '';
}

/** One reply utterance on a review thread (one Manager publishes it once since stage 4a). */
function mapReviewCommentReply(w: Schemas['DeliveryReviewCommentReply']): ReviewCommentReply {
  return {
    id: w.id,
    authorRole: w.authorRole,
    text: w.text,
    at: w.at,
  };
}

/** One durable review-ledger entry (one Manager publishes it once since stage 4a). */
function mapReviewComment(w: Schemas['DeliveryReviewCommentView']): ReviewCommentView {
  return {
    id: w.id,
    anchor: w.anchor,
    anchorText: w.anchorText,
    text: w.text,
    authorRole: w.authorRole,
    round: w.round,
    status: reviewStatus(w.status),
    replies: w.replies.map(mapReviewCommentReply),
    reopened: w.reopened,
    type: reviewType(w.type),
    addressee: reviewAddressee(w.addressee),
  };
}

/**
 * Decode the {kind, model} envelope into the typed Phase-1+2 envelope.
 *
 * Both casts here are the honest boundary casts, kept deliberately (step4-task4
 * review): `kind` is a plain wire string the server derives from the closed
 * ArtifactKind enum, and `model` is already the generated oneOf union of every
 * `Model*` shape (schema.ts) — but neither is narrowable to the EXACT pairing
 * (kind='mission' implies model:MissionStatement) without a runtime validator,
 * because the wire type only says "one of the 14", not "this one because of
 * that". A 14-branch kind-keyed switch here would just re-state the same
 * trust-the-server assumption one level down (each branch would still need its
 * own cast) without adding a real runtime check, so it was rejected as churn.
 * Every real consumer narrows again on `kind` at the point of use (see
 * adapters.ts `narrow`), which is where a mismatched pairing would actually
 * surface as a wrong-shaped read.
 */
function mapEnvelope(w: { kind: string; model?: unknown }): ArtifactModelEnvelope {
  const env: ArtifactModelEnvelope = { kind: w.kind as ArtifactKindFull };
  if (w.model !== undefined && w.model !== null) {
    env.model = w.model as NonNullable<ArtifactModelEnvelope['model']>;
  }
  return env;
}

// mapProjectEnvelope is DELETED with the Phase-2 session mapper it decoded for (stage 4b2
// Task 5): mapEnvelope is the one envelope decoder now, because there is one session view.
// ProjectArtifactModelEnvelope itself STAYS — the Phase-2 slot renderers read it off the
// project view (see toRiskModelView and friends in projectAdapters.ts).

// --- project catalog + head-state ------------------------------------------

export function mapProjectSummary(w: Schemas['DeliveryProjectSummary']): ProjectSummary {
  return {
    projectId: w.ProjectID,
    name: w.Name,
    owner: w.Owner,
    phase: projectPhaseFromOrdinal(w.Phase),
    committedCount: w.CommittedCount,
    totalCount: w.TotalCount,
    updatedAt: w.UpdatedAt,
    // Operating (Task 14, finish-construction): the catalog's derived construction-
    // complete signal (Task 13's isConstructionComplete, mirrored client-side by
    // deriveOperating — see operating.ts). Omitted (nil) unless true, mirroring
    // the wire field's own "omitempty" convention.
    ...(w.ConstructionComplete === true ? { constructionComplete: true } : {}),
  };
}

function mapResearchInput(w: Schemas['DeliveryResearchInput']): ResearchInput {
  return { sources: (w.sources ?? []).map((s) => ({ title: s.title, content: s.content })) };
}

function mapSlot(w: Schemas['DeliveryArtifactSlotView']): ArtifactSlotView {
  // PM-P1-2: the server records why a committed slot went stale as
  // `staleBasisCause: {upstreamKind, upstreamRevision}` (omitempty — absent when
  // not stale or when the slot went stale before cause recording existed).
  // Compose the operator-facing string here; absent cause falls back to the
  // popover's generic copy.
  const rawCause = (
    w as { staleBasisCause?: { upstreamKind?: unknown; upstreamRevision?: unknown } }
  ).staleBasisCause;
  const staleCause =
    rawCause && typeof rawCause.upstreamKind === 'string' && rawCause.upstreamKind.length > 0
      ? typeof rawCause.upstreamRevision === 'number'
        ? `${rawCause.upstreamKind} (rev ${String(rawCause.upstreamRevision)})`
        : rawCause.upstreamKind
      : undefined;
  // PM-P2-4: the server records commit provenance as
  // `provenance: {committedAt, approvedBy, draftedBy}` (each field omitempty; the whole
  // object absent on never-committed / pre-provenance slots).
  const rawProv = (
    w as { provenance?: { committedAt?: unknown; approvedBy?: unknown; draftedBy?: unknown } }
  ).provenance;
  const provenance = rawProv
    ? {
        ...(typeof rawProv.committedAt === 'string' && rawProv.committedAt.length > 0
          ? { committedAt: rawProv.committedAt }
          : {}),
        ...(typeof rawProv.approvedBy === 'string' && rawProv.approvedBy.length > 0
          ? { approvedBy: rawProv.approvedBy }
          : {}),
        ...(typeof rawProv.draftedBy === 'string' && rawProv.draftedBy.length > 0
          ? { draftedBy: rawProv.draftedBy }
          : {}),
      }
    : undefined;
  return {
    // Same honest boundary cast as mapEnvelope's `kind` — see its doc comment.
    kind: w.kind as ArtifactKindFull,
    stage: w.stage,
    model: mapEnvelope(w.model),
    ...(w.notes !== undefined && w.notes !== null ? { notes: w.notes } : {}),
    ...(w.revisions !== undefined ? { revisions: w.revisions } : {}),
    ...(w.staleBasis === true ? { staleBasis: true } : {}),
    ...(typeof staleCause === 'string' && staleCause.length > 0 ? { staleCause } : {}),
    // The same cause, structured — the graph's M0 gate names it in its own words.
    ...(rawCause && typeof rawCause.upstreamKind === 'string' && rawCause.upstreamKind.length > 0
      ? {
          staleCauseKind: rawCause.upstreamKind,
          ...(typeof rawCause.upstreamRevision === 'number'
            ? { staleCauseRevision: rawCause.upstreamRevision }
            : {}),
        }
      : {}),
    ...(provenance && Object.keys(provenance).length > 0 ? { provenance } : {}),
  };
}

function mapGitRow(w: Schemas['DeliveryActivityGitStatus']): GitRow {
  return {
    branchName: w.BranchName,
    ...(w.PrNumber > 0 ? { prNumber: w.PrNumber } : {}),
    ...(w.PrURL.length > 0 ? { prUrl: w.PrURL } : {}),
    ciStatus: ciStatusFromOrdinal(w.CICheck),
    ...(w.CRLabel.length > 0 ? { crLabel: w.CRLabel } : {}),
    ...(w.IsRevert ? { isRevert: w.IsRevert } : {}),
    updatedAt: w.UpdatedAt,
  };
}

/**
 * The wire carries '' for the zero origin, which means SYNTHESIZED. Mapping it to
 * anything else — or defaulting an unknown value to 'observed' — is precisely how
 * a fabricated row would launder itself across the boundary.
 */
function mapOrigin(o: string | null | undefined): RecordOriginRow {
  return o === 'observed' || o === 'backfilled' ? o : 'synthesized';
}

/**
 * The wire carries '' for the zero outcome (no decision yet). Mapping an
 * unrecognized string to a real outcome (e.g. 'passed') would render an
 * attempt as succeeded — or rejected, or failed — when the server sent
 * nothing recognizable. An unknown outcome degrades to the pending/empty
 * member, never to a real one.
 */
function mapOutcome(o: string): TaskAttemptRow['outcome'] {
  return o === 'passed' || o === 'rejected' || o === 'failed' || o === 'skipped' ? o : '';
}

/**
 * The wire carries '' for the zero evidence kind (no reference). Mapping an
 * unrecognized string to a real kind would send a click-through to the wrong
 * detail surface — claiming to point at an episode or a contract when it
 * points at nothing recognizable. An unknown kind degrades to the none/empty
 * member, never to a real one.
 */
function mapEvidenceKind(k: string): EvidenceRefRow['kind'] {
  return k === 'episode' || k === 'artifact' || k === 'contract' || k === 'git' ? k : '';
}

function mapTaskAttempt(a: Schemas['DeliveryTaskAttempt']): TaskAttemptRow {
  return {
    attemptId: a.attemptId,
    task: a.task,
    phase: a.phase,
    attempt: a.attempt,
    // exactOptionalPropertyTypes: an optional field must be OMITTED, not set to
    // `undefined` — so each optional key is conditionally spread rather than
    // always-assigned.
    ...(a.actor !== undefined && a.actor.length > 0 ? { actor: a.actor } : {}),
    ...(a.startedAt !== undefined && a.startedAt !== null ? { startedAt: a.startedAt } : {}),
    ...(a.endedAt !== undefined && a.endedAt !== null ? { endedAt: a.endedAt } : {}),
    outcome: mapOutcome(a.outcome),
    evidence: { kind: mapEvidenceKind(a.evidence.kind), ref: a.evidence.ref },
    provenance: {
      origin: mapOrigin(a.provenance.origin),
      ...(a.provenance.generator !== undefined && a.provenance.generator.length > 0
        ? { generator: a.provenance.generator }
        : {}),
      ...(a.provenance.generatedAt !== undefined && a.provenance.generatedAt !== null
        ? { generatedAt: a.provenance.generatedAt }
        : {}),
      ...(a.provenance.basis !== undefined && a.provenance.basis.length > 0
        ? { basis: a.provenance.basis }
        : {}),
    },
  };
}

function mapPhaseCompletion(p: Schemas['DeliveryPhaseCompletion']): PhaseRow {
  return {
    phase: p.Phase,
    weight: p.Weight,
    label: p.Label,
    completed: p.Completed,
    ...(p.completedAt != null ? { completedAt: p.completedAt } : {}),
  };
}

// Exported for direct unit-testing of the row mapping (mapProjectState remains
// the seam every hook actually reaches this through).
export function mapConstructionRow(
  w: Schemas['DeliveryActivityConstructionStatus']
): ConstructionRow {
  // The server refuses to guess a type it cannot classify: Type/Kind/Variant sit
  // at their zero value and Phases is empty. Surfacing a derived 'service' kind
  // for one of those unclassified rows (an id the committed list does not carry) would
  // fabricate an entire lifecycle at the UI boundary, so `kind` is gated on
  // `classified` rather than being sourced from Type unconditionally. (The wire
  // type already pins `classified` to `boolean` — a dropped/missing flag can
  // never decode to `true`.)
  const classified = w.classified;
  const kind = classified ? activityRowKindFromOrdinal(w.Type) : undefined;
  // `Variant` is absent on the wire for the zero value (TestVariantNone: every
  // non-testing activity, and a testing row minted before the plan/systemTest
  // variants were retired) — no variant, no lifecycle.
  const variant =
    kind === 'testing' && w.Variant !== undefined
      ? testingVariantFromOrdinal(w.Variant)
      : undefined;
  // status/currentLifecyclePhase are gated on `classified` for the SAME reason
  // as `kind`: ActivityBuildStatus(0) is the real, named state
  // BuildInConstruction (not omitempty on the wire), so an unclassified row's
  // zero value would otherwise read as a confident, false "In construction"
  // chip. Gating here — once, at the mapping boundary — is cheaper than
  // auditing every consumer for a `classified` check it might forget.
  //
  // `status` carries a SECOND gate the other two do not need. The server derives
  // the coarse status from the row's resolved phase completions, and every
  // planned-no-record row resolves to none of them (no stored phases, no attempt
  // ledger) — the same BuildInConstruction zero surfaces, this time on a row
  // that IS classified. hasBuildEvidence is the server's own report of that, so
  // it is read here rather than re-derived from `phases.length` (which the
  // server may materialize from the profile for other reasons).
  //
  // Read the same way `classified` is, and for the same reason: the wire type
  // pins it to `boolean` and the field is `required` in the schema, so a dropped
  // flag can never decode to `true` — it decodes falsy, which is the safe
  // direction (no evidence ⇒ no status). Coercing it explicitly (`=== true`,
  // `Boolean(...)`) is what the reader would prefer but both forms are rejected
  // by the lint gate as redundant against the declared type.
  const hasBuildEvidence = w.hasBuildEvidence;
  const status =
    classified && hasBuildEvidence ? buildStatusRowFromOrdinal(w.BuildStatus) : undefined;
  // …and gated on a NON-EMPTY value as well, which is the half this mapper was
  // missing: `CurrentPhase` is an ordinary string with no omitempty, so a
  // classified row the server has not started reporting a phase for arrives as
  // `''` — every row nothing has started on, each of them then carrying a
  // present field naming a phase called nothing. Its four siblings (kind,
  // status, worstOrigin, layer/layerBand) all drop at their zero value; this one
  // now does too, so "the server said nothing" is ABSENT here rather than being
  // re-detected by every consumer (a decision would be submitted against an
  // empty phase, a `phase · ` label would dangle, and activityTree.ts had to
  // normalize it back out).
  const currentLifecyclePhase =
    classified && w.CurrentPhase.length > 0 ? w.CurrentPhase : undefined;
  // FailureReason/FailureDetail are only meaningful on a terminal-fail row: every
  // other row carries the zero-value reason (`unknown`) and an empty detail, so
  // they are dropped rather than decorating healthy rows with a phantom failure.
  const failureReason = failureReasonFromOrdinal(w.FailureReason);
  const carriesFailure = failureReason !== 'unknown';
  // worstOrigin is gated on a NON-EMPTY ledger for the same reason as kind/status:
  // the server's roll-up seeds an empty ledger to 'observed' — right as an aggregate
  // (nothing was derived from anything unknown), a trap at row level, where it reads
  // as "recorded" for a row about which nothing is known. The seed itself is correct
  // and stays put on the server; making it 'synthesized' instead would tar every
  // empty-ledger row as fabricated, which is a different lie.
  const attempts = (w.attempts ?? []).map(mapTaskAttempt);
  const pendingNotes = pendingOperatorNoteCount(w.operatorNotes);
  // layer/layerBand (task 11, construction-UI-rewrite stage A; read here in stage B —
  // this mapper predated that task). "" is LayerForActivity's own real return for a
  // row that draws in the project-wide band rather than the layer stack, so it is
  // dropped the same way an unclassified row's kind is dropped — never surfaced as a
  // fabricated Layer value.
  return {
    activityId: w.ActivityID,
    ...(kind !== undefined ? { kind } : {}),
    ...(variant !== undefined ? { variant } : {}),
    ...(status !== undefined ? { status } : {}),
    ...(currentLifecyclePhase !== undefined ? { currentLifecyclePhase } : {}),
    ...(carriesFailure ? { failureReason } : {}),
    ...(carriesFailure && w.FailureDetail.length > 0 ? { failureDetail: w.FailureDetail } : {}),
    phases: (w.Phases ?? []).map(mapPhaseCompletion),
    attempts,
    // A dropped flag must not read as classified.
    classified,
    hasBuildEvidence,
    // Required on the wire, so a dropped flag decodes falsy — the safe direction
    // (an unrecorded row claims nothing), exactly as `classified` is read above.
    recorded: w.recorded,
    // The pump's own dispatch/finish stamps (Stage C). null or absent is "the pump
    // never wrote one" — dropped, never surfaced as a present-but-empty time.
    ...(w.startedAt != null ? { startedAt: w.startedAt } : {}),
    ...(w.completedAt != null ? { completedAt: w.completedAt } : {}),
    // The server omits worstOrigin on an unrecorded row; on a recorded one it is
    // still dropped here over an empty ledger (see the comment above `attempts`).
    ...(attempts.length > 0 && w.worstOrigin !== undefined
      ? { worstOrigin: mapOrigin(w.worstOrigin) }
      : {}),
    ...(w.layer !== '' ? { layer: w.layer as Layer } : {}),
    ...(w.layerBand !== '' ? { layerBand: w.layerBand as 'layered' | 'projectWide' } : {}),
    // Gated on `classified` like kind/status: the server only derives it for a row it
    // could type, and a row this client treats as unclassified asserts nothing.
    ...(classified && w.pendingResume !== undefined
      ? { pendingResume: mapPendingResume(w.pendingResume) }
      : {}),
    // Dropped at zero, like its siblings: "no pending note" is ABSENT.
    ...(pendingNotes > 0 ? { pendingOperatorNotes: pendingNotes } : {}),
  };
}

/** The skip kind (DeliveryOperatorNoteKind 5): recorded, never delivered. */
const OPERATOR_NOTE_KIND_SKIP = 5;

/**
 * How many of a row's operator notes are still PENDING: no dispatch has carried them
 * (no deliveredToAttemptId) and they are of a kind that is delivered at all (a skip
 * note never is — nothing runs after a skip). The server's own rule
 * (projectstate.PendingOperatorNotes), read off the wire rather than re-invented.
 */
export function pendingOperatorNoteCount(
  notes: Schemas['DeliveryOperatorNote'][] | null | undefined
): number {
  let n = 0;
  for (const note of notes ?? []) {
    const delivered = note.deliveredToAttemptId !== undefined && note.deliveredToAttemptId !== '';
    if (!delivered && note.kind !== OPERATOR_NOTE_KIND_SKIP) n++;
  }
  return n;
}

const PENDING_REASONS: readonly PendingDependencyReason[] = [
  'notBuilt',
  'builtNotIntegrated',
  'milestoneNotReached',
  'unresolved',
];

/**
 * The server's pendingResume, narrowed. A reason this client cannot place is read
 * as `unresolved` — "we cannot say why" — never as `notBuilt`, which would be a
 * specific claim about the dependency the server did not make.
 */
function mapPendingResume(w: Schemas['DeliveryPendingResume']): PendingResumeRow {
  return {
    fromPhase: w.fromPhase,
    // Required and non-null on the wire (the server sends [] when next in line).
    waitsOn: w.waitsOn.map((d) => ({
      id: d.id,
      reason: PENDING_REASONS.find((r) => r === d.reason) ?? 'unresolved',
    })),
  };
}

function mapServiceContract(w: Schemas['DeliveryServiceContract']): ServiceContract {
  return {
    component: w.Component,
    layer: w.Layer,
    stereotype: w.Stereotype,
    volatility: w.Volatility,
    status: w.Status,
    errorModel: w.ErrorModel,
    idempotency: w.Idempotency,
    ...(w.DataContracts !== null ? { dataContracts: w.DataContracts } : {}),
    ...(w.Inbound !== null
      ? { inbound: w.Inbound.map((p) => ({ name: p.Name, layer: p.Layer, how: p.How })) }
      : {}),
    ...(w.Outbound !== null
      ? { outbound: w.Outbound.map((p) => ({ name: p.Name, layer: p.Layer, how: p.How })) }
      : {}),
    ...(w.Ops !== null
      ? {
          ops: w.Ops.map((o) => ({
            signature: o.Signature,
            stereotype: o.Stereotype,
            note: o.Note,
            ...(o.Inputs !== null
              ? {
                  inputs: o.Inputs.map((s) => ({
                    name: s.Name,
                    fields: (s.Fields ?? []).map((f) => ({
                      name: f.Name,
                      type: f.Type,
                      note: f.Note,
                    })),
                  })),
                }
              : {}),
            ...(o.Outputs !== null
              ? {
                  outputs: o.Outputs.map((s) => ({
                    name: s.Name,
                    fields: (s.Fields ?? []).map((f) => ({
                      name: f.Name,
                      type: f.Type,
                      note: f.Note,
                    })),
                  })),
                }
              : {}),
          })),
        }
      : {}),
    ...(w.Revisions !== null
      ? {
          revisions: w.Revisions.map((r) => ({
            rev: r.Rev,
            at: r.At,
            by: r.By,
            byActivity: r.ByActivity,
            summary: r.Summary,
          })),
        }
      : {}),
  };
}

function mapEvPoint(w: Schemas['DeliveryEvPoint']): EvPoint {
  return {
    week: w.week,
    earnedPct: w.earnedPct,
    plannedPct: w.plannedPct,
    note: w.note,
    ...(w.acPct !== undefined ? { acPct: w.acPct } : {}),
  };
}

function mapConstructionProgress(w: Schemas['DeliveryConstructionProgress']): ConstructionProgress {
  // Go nil slices serialize as JSON `null` (not omitted), so guard null too.
  const points = w.points ?? undefined;
  return {
    week: w.Week,
    totalWeeks: w.TotalWeeks,
    handOffModel: w.HandOffModel,
    supervisionCap: w.SupervisionCap,
    ev: {
      weeks: w.EV.weeks ?? [],
      earned: w.EV.earned ?? [],
      planned: w.EV.planned ?? [],
      spi: w.EV.spi,
    },
    ...(points !== undefined && points.length > 0 ? { points: points.map(mapEvPoint) } : {}),
  };
}

function mapRecord<W, A>(
  m: Record<string, W> | null | undefined,
  f: (w: W) => A
): Record<string, A> | undefined {
  // Go nil maps serialize as JSON `null` (not omitted), so guard null too
  // (mirrors the findings/failureReason null-handling elsewhere in this file).
  if (m === undefined || m === null) return undefined;
  const keys = Object.keys(m);
  if (keys.length === 0) return undefined;
  const out: Record<string, A> = {};
  for (const k of keys) out[k] = f(m[k] as W);
  return out;
}

export function mapProjectState(w: Schemas['DeliveryProjectState']): ProjectStateWithGit {
  const base: ProjectState = {
    projectId: w.ProjectID,
    name: w.Name,
    owner: w.Owner,
    phase: projectPhaseFromOrdinal(w.Phase),
    version: w.Version,
    research: mapResearchInput(w.Research),
    slots: (w.Slots ?? []).map(mapSlot),
  };
  const gitRows = mapRecord<Schemas['DeliveryActivityGitStatus'], GitRow>(w.GitRows, mapGitRow) as
    | GitRows
    | undefined;
  // THE ONE WIRE BREAK OF THE ACTIVITY-EXPERIENCE WAVE (spec §5.3, stage-3 task 4).
  // The server's stored map is `.activityExecution` now — renamed from
  // `.activityConstruction` with the row type itself — and the GetProject view it
  // projects renamed with it, so this mapper reads `w.activityExecution`. The SPA-side
  // NAME stays `constructionRows` until the stage-5 Activity Experience replaces the
  // view model wholesale: renaming the domain type here as well would be a second,
  // unbudgeted churn through every construction screen for no reader's benefit.
  //
  // The view row's shape is UNCHANGED: `Phase`, `Phases`, `CurrentPhase`, `Kind` and
  // `BuildStatus` are still on the wire, but the server COMPUTES them from the two
  // append-only ledgers instead of reading them back out of storage. Nothing on this
  // side had to move for that, which is the point of having kept them view fields.
  const constructionRows = mapRecord<
    Schemas['DeliveryActivityConstructionStatus'],
    ConstructionRow
  >(w.activityExecution, mapConstructionRow) as ConstructionRows | undefined;
  const serviceContracts = mapRecord<Schemas['DeliveryServiceContract'], ServiceContract>(
    w.ServiceContracts,
    mapServiceContract
  ) as ServiceContracts | undefined;
  // Operating (Task 14, finish-construction): the ONE deriveOperating call site,
  // fed the raw {Phase, BuildStatus} ordinals off the wire record BEFORE
  // mapConstructionRow collapses them into the display-oriented ConstructionRow
  // shape (which drops the coarse Phase ordinal entirely). Every render site
  // (catalog chip via ProjectSummary.ConstructionComplete, AppShell chip, HomeBase
  // construction card, the Tracker completion panel, the Console begin/resume
  // button) consumes this ONE precomputed boolean rather than re-deriving it.
  // Routed through mapRecord (rather than a bare `w.activityExecution ?? {}`)
  // for its null-guard: schema.ts's generated type omits `| null`, but Go nil
  // maps serialize as JSON `null` on the wire — the same drift mapRecord's own
  // doc comment above notes and guards for every other head-state map.
  // The domain is the COMMITTED activity list, not the rows (Task 7a, mirroring the
  // Go isConstructionComplete): a listed activity with no row has not started.
  const operatingRows = mapRecord(w.activityExecution, (cs) => ({
    phase: cs.Phase,
    buildStatus: cs.BuildStatus,
  }));
  const operating = deriveOperating(
    committedActivityNames(base.slots),
    operatingRows ?? {},
    base.phase
  );
  return {
    ...base,
    ...(gitRows !== undefined ? { gitRows } : {}),
    ...(constructionRows !== undefined ? { constructionRows } : {}),
    ...(serviceContracts !== undefined ? { serviceContracts } : {}),
    ...(w.constructionProgress !== undefined
      ? { constructionProgress: mapConstructionProgress(w.constructionProgress) }
      : {}),
    ...(w.reviewPolicy !== undefined ? { reviewPolicy: w.reviewPolicy } : {}),
    ...(w.testingState !== undefined ? { testingState: mapTestingState(w.testingState) } : {}),
    ...(operating ? { operating: true } : {}),
    // Computed ONCE on the server (constructionStartedFor) and passed through as-is:
    // the SPA never re-derives it from rows or attempts.
    constructionStarted: w.constructionStarted,
    // The recorded operator pause (B1.7), passed through as stored.
    operatorPaused: w.operatorPaused,
    ...(w.pauseReason !== undefined && w.pauseReason !== '' ? { pauseReason: w.pauseReason } : {}),
    // The run state and the pump's halt (FIX-003), passed through as the server folded them.
    runState: w.runState,
    ...(w.pumpHalt !== undefined ? { pumpHalt: w.pumpHalt } : {}),
  };
}

// ── Deterministic component testing (spec §3, §6) ────────────────────────────
// Go nil slices arrive as JSON `null`; the app shapes are never-null arrays.

function arr<T>(v: readonly T[] | null | undefined): T[] {
  return v === null || v === undefined ? [] : [...v];
}

/** The PM coverage view (FPC Task 2.14): every list is never-null on the app side. */
export function mapUseCaseCoverage(w: Schemas['DeliveryUseCaseCoverageView']): UseCaseCoverageView {
  return {
    useCases: arr(w.useCases).map((uc) => ({
      useCase: uc.useCase,
      paths: arr(uc.paths).map((p) => ({
        scenario: p.scenario,
        guards: arr(p.guards),
        door: mapCoverageDoor(p.door),
        replies: arr(p.replies),
        problems: arr(p.problems),
      })),
    })),
  };
}

/** The wire's {kind, model} door envelope as the app's flat discriminated union. */
function mapCoverageDoor(w: Schemas['DeliveryCoverageDoor']): CoverageDoorView {
  switch (w.kind) {
    case 'client':
      return { kind: 'client', client: w.model.client, surface: w.model.surface };
    case 'none':
      return { kind: 'none' };
    case 'pendingArchitecture':
      return { kind: 'pendingArchitecture' };
    default:
      return assertNever(w);
  }
}

/** The wire's {kind, model} argument envelope as the app's flat discriminated union. */
function mapArg(w: Schemas['DeliveryLoweredArgView']): ArgView {
  switch (w.kind) {
    case 'literal':
      return { kind: 'literal', name: w.model.name, value: w.model.value };
    case 'ref':
      return { kind: 'ref', name: w.model.name, ref: w.model.ref };
    default:
      return assertNever(w);
  }
}

function mapExpect(w: Schemas['DeliveryExpectView']): ExpectView {
  switch (w.kind) {
    case 'returns':
      return { kind: 'returns', value: w.model.value };
    case 'fails':
      return { kind: 'fails', code: w.model.code };
    case 'succeeds':
      return { kind: 'succeeds' };
    default:
      return assertNever(w);
  }
}

function mapEnvStep(w: Schemas['DeliveryEnvStepView']): EnvStepView {
  switch (w.kind) {
    case 'advanceClock':
      return { kind: 'advanceClock', duration: w.model.duration };
    case 'failNext':
      return {
        kind: 'failNext',
        component: w.model.component,
        operation: w.model.operation,
        code: w.model.code,
        every: w.model.every,
      };
    default:
      return assertNever(w);
  }
}

function mapSkip(w: Schemas['DeliveryDerivedSkipView']): DerivedSkipView {
  switch (w.kind) {
    case 'waitsOn':
      return { kind: 'waitsOn', blocking: w.model.blocking, component: w.model.component };
    case 'noHost':
      return { kind: 'noHost', capability: w.model.capability, surface: w.model.surface };
    case 'incomplete':
      return { kind: 'incomplete', holes: arr(w.model.holes), reason: w.model.reason };
    default:
      return assertNever(w);
  }
}

function mapProbe(w: Schemas['DeliveryProbeView']): ProbeView {
  return {
    component: w.component,
    operation: w.operation,
    as: w.as,
    inputs: arr(w.inputs).map(mapArg),
    expect: mapExpect(w.expect),
    differential: w.differential,
  };
}

function mapLoweredUI(w: Schemas['DeliveryLoweredUIView']): LoweredUIView {
  return {
    actions: arr(w.actions).map((a) => ({ action: a.action, target: a.target, value: a.value })),
    observations: arr(w.observations).map((o) => ({
      observable: o.observable,
      target: o.target,
      value: o.value,
      immediate: o.immediate,
      ...(o.final !== undefined ? { final: o.final } : {}),
    })),
  };
}

function mapLoweredStep(w: Schemas['DeliveryLoweredStepView']): LoweredStepView {
  return {
    seq: w.seq,
    operation: w.operation,
    principal: w.principal,
    inputs: arr(w.inputs).map(mapArg),
    ...(w.expect !== undefined ? { expect: mapExpect(w.expect) } : {}),
    probes: arr(w.probes).map(mapProbe),
    ...(w.ui !== undefined ? { ui: mapLoweredUI(w.ui) } : {}),
  };
}

function mapLoweredCall(w: Schemas['DeliveryLoweredCallView']): LoweredCallView {
  return {
    component: w.component,
    operation: w.operation,
    as: w.as,
    inputs: arr(w.inputs).map(mapArg),
    expect: mapExpect(w.expect),
  };
}

export function mapLoweredScenario(w: Schemas['DeliveryLoweredScenarioView']): LoweredScenarioView {
  return {
    entry: w.entry,
    browser: w.browser,
    setup: arr(w.setup).map(mapLoweredCall),
    env: arr(w.env).map(mapEnvStep),
    steps: arr(w.steps).map(mapLoweredStep),
    ...(w.skip !== undefined ? { skip: mapSkip(w.skip) } : {}),
  };
}

export function mapScenarioView(w: Schemas['DeliveryScenarioView']): ScenarioView {
  return {
    id: w.id,
    useCase: w.useCase,
    title: w.title,
    path: arr(w.path),
    guards: arr(w.guards).map((g) => ({ at: g.at, guard: g.guard })),
    stimuli: arr(w.stimuli).map((st) => ({
      seq: st.seq,
      node: st.node,
      input: {
        kind: st.input.kind,
        from: st.input.from,
        to: st.input.to,
        op: st.input.op,
        call: st.input.call,
        guard: st.input.guard,
        via: arr(st.input.via),
      },
      replies: arr(st.replies).map((r) => ({
        node: r.node,
        to: r.to,
        lane: r.lane,
        immediate: r.immediate,
      })),
    })),
    ...(w.lowered !== undefined ? { lowered: mapLoweredScenario(w.lowered) } : {}),
  };
}

function mapScenarioResult(w: Schemas['DeliveryScenarioResultView']): ScenarioResultView {
  return {
    scenario: w.scenario,
    status: w.status,
    durationMs: w.durationMs,
    videoRef: w.videoRef,
    traceRef: w.traceRef,
  };
}

export function mapTestRun(w: Schemas['DeliveryTestRunView']): TestRunView {
  return {
    id: w.id,
    activity: w.activity,
    component: w.component,
    revision: w.revision,
    artifact: w.artifact,
    ...(w.startedAt !== undefined && w.startedAt !== null ? { startedAt: w.startedAt } : {}),
    ...(w.endedAt !== undefined && w.endedAt !== null ? { endedAt: w.endedAt } : {}),
    scenarios: arr(w.scenarios).map(mapScenarioResult),
  };
}

function mapTestRunScenario(w: Schemas['DeliveryTestRunScenarioView']): TestRunScenarioView {
  return {
    id: w.id,
    title: w.title,
    guards: arr(w.guards).map((g) => ({ at: g.at, guard: g.guard })),
    status: w.status,
    durationMs: w.durationMs,
    videoRef: w.videoRef,
    traceRef: w.traceRef,
    outputRef: w.outputRef,
  };
}

/**
 * The `testRun` project view, plus the file-URL builder the hook supplies: the
 * view names artifact PATHS (videoRef, traceRef, outputRef) and only the caller
 * knows the endpoint that streams them.
 */
export function mapTestRunPanel(
  w: Schemas['DeliveryDeliveryTestRunView'],
  fileUrl: (path: string) => string
): TestRunPanelView {
  return { ...mapTestRunPanelMember(w, fileUrl), testRuns: [] };
}

function mapTestRunPanelMember(
  w: Schemas['DeliveryDeliveryTestRunView'],
  fileUrl: (path: string) => string
): TestRunPanelMember {
  return {
    run: mapTestRun(w.run),
    scenarios: arr(w.scenarios).map(mapTestRunScenario),
    missing: arr(w.missing),
    unknown: arr(w.unknown),
    expired: w.expired,
    artifact: w.artifact,
    fileUrl,
  };
}

/**
 * The `testRun` project view with its `testRuns` list: the primary panel, plus
 * one panel per contract the gate judges (spec R36). Every member views the ONE
 * CheckRun the server selected (queryTestRunView hands the same run to each
 * contract), so all members share a run id and an artifact, and an `outputRef`
 * names the same file whichever member is on screen. `fileUrl` still takes the
 * run id from each member's own `run.id` rather than assuming that.
 */
export function mapTestRunPanels(
  w: {
    testRun: Schemas['DeliveryDeliveryTestRunView'];
    testRuns?: Schemas['DeliveryDeliveryTestRunView'][] | null | undefined;
  },
  fileUrl: (runId: string, path: string) => string
): TestRunPanelView {
  const one = (r: Schemas['DeliveryDeliveryTestRunView']): TestRunPanelMember =>
    mapTestRunPanelMember(r, (path) => fileUrl(r.run.id, path));
  return { ...one(w.testRun), testRuns: arr(w.testRuns).map(one) };
}

/**
 * The wire types these members as bare strings; the app narrows them. A value
 * this app does not know degrades to an explicit 'unknown' member (as every other
 * enum-string mapper here does) so one new server value cannot reject the whole
 * spec, and an unrecognised check status is never read as a pass.
 */
function known<T extends string>(allowed: readonly T[], v: string): T | 'unknown' {
  return allowed.find((a) => a === v) ?? 'unknown';
}

const CHECK_KINDS = ['rule', 'command', 'scenario'] as const;
const CHECK_STATUSES = ['pass', 'fail', 'skip', 'timeout'] as const;
const MODEL_SOURCES = ['projectOverride', 'charter'] as const;

function mapSpecCheck(w: Schemas['DeliveryTaskSpecCheckView']): SpecCheckView {
  const s = w.source;
  const rulePrefixes = arr(s.rulePrefixes);
  const ruleIds = arr(s.ruleIds);
  const argv = arr(s.argv);
  return {
    id: w.id,
    kind: known(CHECK_KINDS, w.kind),
    title: w.title,
    source: {
      ...(rulePrefixes.length > 0 ? { rulePrefixes } : {}),
      ...(ruleIds.length > 0 ? { ruleIds } : {}),
      ...(s.ruleSlot !== undefined ? { ruleSlot: s.ruleSlot } : {}),
      ...(argv.length > 0 ? { argv } : {}),
      ...(s.dir !== undefined ? { dir: s.dir } : {}),
      ...(s.scenario !== undefined ? { scenario: s.scenario } : {}),
      ...(s.contract !== undefined ? { contract: s.contract } : {}),
      ...(s.useCase !== undefined ? { useCase: s.useCase } : {}),
    },
    timeoutSec: w.timeoutSec,
  };
}

function mapCheckResult(w: Schemas['DeliveryCheckResultView']): CheckResultView {
  return {
    checkId: w.checkId,
    kind: w.kind,
    status: known(CHECK_STATUSES, w.status),
    durationMs: w.durationMs,
    ...(w.outputRef !== undefined && w.outputRef !== '' ? { outputRef: w.outputRef } : {}),
    ...(w.traceRef !== undefined && w.traceRef !== '' ? { traceRef: w.traceRef } : {}),
    ...(w.videoRef !== undefined && w.videoRef !== '' ? { videoRef: w.videoRef } : {}),
  };
}

function mapCheckRun(w: Schemas['DeliveryDeliveryCheckRunView']): CheckRunView {
  return {
    id: w.id,
    activity: w.activity,
    task: w.task,
    revision: w.revision,
    specHash: w.specHash,
    ...(w.startedAt !== undefined && w.startedAt !== null ? { startedAt: w.startedAt } : {}),
    ...(w.endedAt !== undefined && w.endedAt !== null ? { endedAt: w.endedAt } : {}),
    artifact: w.artifact,
    results: arr(w.results).map(mapCheckResult),
  };
}

/**
 * The `taskSpec` project view. The wire's lists are nullable (a Go nil slice) and
 * its enums are bare strings; the app gets plain arrays and narrowed unions. A
 * missing `checkRun` stays missing — "not run" (spec R35), not an error.
 */
export function mapTaskSpec(w: Schemas['DeliveryDeliveryTaskSpecView']): TaskSpecView {
  return {
    activity: w.activity,
    task: w.task,
    identity: {
      kind: w.identity.kind,
      title: w.identity.title,
      phase: w.identity.phase,
      command: w.identity.command,
      agent: w.identity.agent,
      workerClass: w.identity.workerClass,
      artifactKind: w.identity.artifactKind,
      exitCriterion: w.identity.exitCriterion,
      mode: w.identity.mode,
    },
    model: {
      id: w.model.id,
      source: known(MODEL_SOURCES, w.model.source),
      estimate: {
        tokensIn: w.model.estimate.tokensIn,
        tokensOut: w.model.estimate.tokensOut,
        usd: w.model.estimate.usd,
      },
    },
    prompt: {
      text: w.prompt.text,
      tokens: w.prompt.tokens,
      charter: w.prompt.charter,
      skills: arr(w.prompt.skills),
    },
    tools: { mcp: arr(w.tools.mcp), builtin: arr(w.tools.builtin) },
    editScope: {
      components: arr(w.editScope.components).map((c) => ({ id: c.id, paths: arr(c.paths) })),
      extra: arr(w.editScope.extra),
      stateOnly: w.editScope.stateOnly,
    },
    checks: arr(w.checks).map(mapSpecCheck),
    hash: w.hash,
    ...(w.checkRun !== undefined ? { checkRun: mapCheckRun(w.checkRun) } : {}),
    specChanged: w.specChanged,
  };
}

export function mapTestingState(w: Schemas['DeliveryTestingStateView']): TestingStateView {
  return {
    testRuns: w.testRuns === null ? null : w.testRuns.map(mapTestRun),
    defects:
      w.defects === null
        ? null
        : w.defects.map((d) => ({ id: d.id, title: d.title, severity: d.severity, note: d.note })),
  };
}

/**
 * The activity names of the COMMITTED Phase-2 activity list (slot 9), in authored
 * order: the domain deriveOperating iterates, as the Go isConstructionComplete does.
 * Empty when no activity list is committed.
 *
 * IT IS NOT A PHASE-2-SEAL PROXY, and it used to read like one. Since 2026-10-02 project
 * BIRTH commits a THREE-activity design-prefix list (requirements/architecture/
 * projectDesign), so a committed, non-empty list says nothing about the seal. What keeps a
 * pre-seal project from reading as operating is deriveOperating's own first clause,
 * `projectPhase !== 'construction'` — exactly as the Go isConstructionComplete relies on
 * its phase clause.
 */
function committedActivityNames(slots: readonly ArtifactSlotView[]): string[] {
  const slot = slots.find((s) => s.kind === 'activityList');
  if (slot === undefined || ARTIFACT_STAGE_ORDINAL_TO_APP[slot.stage] !== 'committed') return [];
  // Same honest boundary cast ConstructionConsole's committedEnvelope makes: a
  // committed activityList slot's envelope IS the Phase-2 envelope.
  const model = narrowProject(
    slot.model as unknown as ProjectArtifactModelEnvelope,
    'activityList'
  );
  return (model?.activities ?? []).map((a) => a.name);
}

// --- system-design session -------------------------------------------------

/**
 * Decode the ONE derived session view. It serves BOTH design halves since stage 4b2 Task 5:
 * `artifactKindFullFromOrdinal` is one table for all seventeen kinds, and the stage vocabulary
 * the server can emit through this door is {committed, withdrawn, draftFailed}.
 *
 * EIGHT MEMBERS LEFT THE WIRE with stage 4b2's model edit — critique, findings,
 * failureRunUrl, runUrl, stageName, activeRole, activeStep, round — and this mapper
 * decoded seven of them. They had ZERO producers anywhere in the server once 4b1 retired
 * the live design rail, so each decode was a branch that could never be taken and each
 * field a reader could never see. Deleting them removes dead UI, not a feature: what a
 * derived view of a durable slot can say is {projectId, artifactKind, stage, draft,
 * failureReason?, reviewThread?} and it says all of it.
 */
export function mapSessionState(
  w: Schemas['DeliveryDesignArtifactSessionView']
): SessionStateResponse {
  const artifactKind = systemArtifactKindFromOrdinal(w.artifactKind);
  return {
    projectId: w.projectId,
    artifactKind,
    stage: sessionStageFromOrdinal(w.stage),
    view: {
      projectId: w.projectId,
      artifactKind,
      stage: w.stage,
      draft: mapEnvelope(w.draft),
      ...(w.failureReason !== undefined && w.failureReason !== null
        ? { failureReason: w.failureReason }
        : {}),
      ...(w.reviewThread !== undefined && w.reviewThread !== null
        ? { reviewThread: w.reviewThread.map(mapReviewComment) }
        : {}),
    },
  };
}

// The project-design session mapper is DELETED (stage 4b2 Task 5). `projectSession` is never
// set on the wire again: mapSessionState answers for all seventeen artifact kinds, because
// the two derived views were the same projection of the same slot into two types. The model
// edit landed (Task 7, `ebfc1a42`), so `DeliveryProjectSessionStateView` is gone from
// schema.ts and from openapi.yaml — there is no wire type left for a mapper to take.

// --- construction session --------------------------------------------------

/** One reviewer roster off the wire, shared by the session's gates and the task view. */
function mapReviewSet(
  w: NonNullable<Schemas['DeliveryAwaitingTaskGate']['reviewSet']>
): ConstructionReviewSet {
  return {
    ...(w.reviewers !== undefined && w.reviewers !== null
      ? {
          reviewers: w.reviewers.map((r) => ({
            role: r.role,
            perspective: r.perspective,
            ...(r.referenceArtifact !== undefined && r.referenceArtifact !== null
              ? { referenceArtifact: r.referenceArtifact }
              : {}),
            mayAmend: r.mayAmend,
          })),
        }
      : {}),
  };
}

/** ONE task's live gate off the session view (stage 4b3: the gate facts are per task). */
function mapAwaitingTaskGate(w: Schemas['DeliveryAwaitingTaskGate']): AwaitingTaskGate {
  return {
    taskId: w.taskId,
    gate: w.gate,
    ...(w.reviewSet !== undefined ? { reviewSet: mapReviewSet(w.reviewSet) } : {}),
    ...(w.reviewSetError != null ? { reviewSetError: w.reviewSetError } : {}),
    awaitingSince: w.awaitingSince,
    ...(w.awaitingUntil != null ? { awaitingUntil: w.awaitingUntil } : {}),
    redraftExhausted: w.redraftExhausted,
  };
}

export function mapConstructionSession(
  w: Schemas['DeliveryConstructionSessionView']
): ConstructionSessionState {
  return {
    projectId: w.projectId,
    ...(w.activityId !== undefined ? { activityId: w.activityId } : {}),
    stage: constructionStageFromOrdinal(w.stage),
    ...(w.pipelinePhase !== undefined
      ? { pipelinePhase: pipelinePhaseFromOrdinal(w.pipelinePhase) }
      : {}),
    view: {
      projectId: w.projectId,
      ...(w.activityId !== undefined ? { activityId: w.activityId } : {}),
      stage: w.stage,
      ...(w.pipelinePhase !== undefined ? { pipelinePhase: w.pipelinePhase } : {}),
      ...(w.variance !== undefined
        ? {
            variance: {
              projectId: w.variance.projectId,
              activityId: w.variance.activityId,
              summary: w.variance.summary,
            },
          }
        : {}),
      // The gate occurrences (B1.2, made PLURAL by stage 4b3). Optional on the app type so
      // a view served by a server with no gate open maps to a view that simply lacks the
      // key — the absence IS "nobody is being waited on", and the SPA must not read it as
      // "an older server". The order is the server's, which is sorted by task id.
      ...(w.awaitingTasks != null
        ? { awaitingTasks: w.awaitingTasks.map(mapAwaitingTaskGate) }
        : {}),
      ...('attempt' in w ? { attempt: w.attempt } : {}),
      ...('attemptBudget' in w ? { attemptBudget: w.attemptBudget } : {}),
    },
  };
}

// --- operations ------------------------------------------------------------

export function mapOperationsView(w: Schemas['OperationsOperatedSystemView']): OperationsView {
  return {
    operatedAppId: w.OperatedAppID,
    phase: runtimePhaseFromOrdinal(w.Phase),
    inFlight: w.InFlight,
    health: {
      sloMet: w.Health.SloMet,
      detail: w.Health.Detail,
      phase: runtimePhaseFromOrdinal(w.Health.Phase),
    },
    slos: (w.Slos ?? []).map((s) => ({
      component: s.Component,
      objective: s.Objective,
      sloMet: s.SloMet,
      healthy: s.Healthy,
    })),
    autoscaler: {
      mode: autoscalerModeFromOrdinal(w.Autoscaler.Mode),
    },
    currentRunRate: mapMoney(w.CurrentRunRate),
  };
}

export function mapCostProjection(
  operatedAppId: string,
  w: Schemas['OperationsCostProjectionSeam']
): CostProjection {
  return {
    operatedAppId,
    currentRunRate: mapMoney(w.CurrentRunRate),
    projectedMonthlyCost: mapMoney(w.ProjectedMonthlyCost),
    scaleWhatIfCurve: (w.ScaleWhatIfCurve.Points ?? []).map((p) => ({
      replicas: p.Replicas,
      projectedMonthlyCost: mapMoney(p.ProjectedMonthlyCost),
    })),
  };
}

// --- episodes (SP1 capture seam) --------------------------------------------
//
// DeliveryEpisodeRecordView (and its Usage/Lineage/SubagentSpan/TimelineEvent/
// Timeline siblings) used to be three byte-identical schemas, one per design/
// construction manager namespace, which these mappers took in through a
// three-member union. Stage 4a's one Manager publishes each exactly once, so the
// unions collapsed to a single parameter type — same as mapFinding and
// mapReviewComment above.

function episodeKindFromOrdinal(ordinal: number): EpisodeKind {
  return EPISODE_KIND_ORDINAL_TO_APP[ordinal] ?? 'design';
}

function episodeOutcomeFromOrdinal(ordinal: number): EpisodeOutcome {
  return EPISODE_OUTCOME_ORDINAL_TO_APP[ordinal] ?? 'gap';
}

function mapEpisodeUsage(w: Schemas['DeliveryEpisodeUsage']): EpisodeUsage {
  return { in: w.in, out: w.out, cacheRead: w.cacheRead, cacheCreate: w.cacheCreate };
}

function mapEpisodeLineage(w: Schemas['DeliveryEpisodeLineage']): EpisodeLineage {
  return {
    workflowId: w.workflowId,
    runId: w.runId,
    ...(w.activityId !== undefined ? { activityId: w.activityId } : {}),
  };
}

function mapSubagentSpan(w: Schemas['DeliverySubagentSpan']): SubagentSpan {
  return {
    toolUseId: w.toolUseId,
    ...(w.startedAt !== undefined ? { startedAt: w.startedAt } : {}),
    ...(w.endedAt !== undefined ? { endedAt: w.endedAt } : {}),
  };
}

export function mapEpisodeRecordView(w: Schemas['DeliveryEpisodeRecordView']): EpisodeRecordView {
  return {
    episodeId: w.episodeId,
    kind: episodeKindFromOrdinal(w.kind),
    targetRef: w.targetRef,
    outcome: episodeOutcomeFromOrdinal(w.outcome),
    usage: mapEpisodeUsage(w.usage),
    startedAt: w.startedAt,
    endedAt: w.endedAt,
    ...(w.lineage !== undefined ? { lineage: mapEpisodeLineage(w.lineage) } : {}),
    ...(w.gapReason !== undefined ? { gapReason: w.gapReason } : {}),
    ...(w.model !== undefined ? { model: w.model } : {}),
    ...(w.workerClass !== undefined ? { workerClass: w.workerClass } : {}),
    ...(w.streamedUsage !== undefined ? { streamedUsage: mapEpisodeUsage(w.streamedUsage) } : {}),
    ...(w.toolCallCounts !== undefined ? { toolCallCounts: w.toolCallCounts } : {}),
    ...(w.subagentSpans !== undefined
      ? { subagentSpans: w.subagentSpans.map(mapSubagentSpan) }
      : {}),
    ...(w.numTurns !== undefined ? { numTurns: w.numTurns } : {}),
    ...(w.costUsd !== undefined ? { costUsd: w.costUsd } : {}),
    ...(w.tracePath !== undefined ? { tracePath: w.tracePath } : {}),
  };
}

/**
 * TimelineEvent.raw is server-typed as `*json.RawMessage` (Go) — `json.RawMessage`
 * has no OAS shape, so the generator emits `type: null` for it and schema.ts's
 * `raw` field is typed `null` only. CORRECTED 2026-08-02 review (C1): the field is
 * NOT a JSON-encoded string at runtime. `*json.RawMessage.MarshalJSON` writes its
 * bytes VERBATIM into the parent JSON, so when the server's own encoding/json
 * marshals a TimelineEvent, `raw` embeds as a nested JSON OBJECT —
 * `{"seq":1,"eventType":"assistant","raw":{"type":"assistant","message":{...}}}` —
 * never as an escaped string. `omitempty` on the pointer means the key is simply
 * ABSENT (not present-as-null) when there is no payload. See
 * server/internal/manager/construction/constructionmanager.go's
 * `episodeTimelineEvents` (Raw: &raw[i], one full stream-json trace line per
 * event) and contract.gen.go's `Raw *json.RawMessage \`json:"raw,omitempty"\`` for
 * the server-side ground truth, and utilities/episodeRawEvent.ts's
 * `parseRawEvent` (which accepts EITHER an object or, defensively, a string) for
 * the consumer side.
 *
 * The app type widens `raw` to `unknown` (no assumed shape at all — see
 * contracts/types.ts) rather than encoding a specific runtime type here, since
 * the honest wire type is "whatever JSON value the pointer held", not a string.
 */
function mapTimelineEvent(w: Schemas['DeliveryTimelineEvent']): TimelineEvent {
  // `w.raw`'s STATIC type is `null | undefined` (schema.ts's placeholder for the
  // unrepresentable json.RawMessage — see the doc comment above), but its REAL
  // runtime value is an arbitrary JSON value whenever present. Explicitly
  // annotating the local as `unknown` erases that too-narrow static type for
  // every downstream read, rather than lying with a same-shape `as` cast.
  const raw: unknown = w.raw;
  return {
    seq: w.seq,
    eventType: w.eventType,
    ...(raw !== undefined && raw !== null ? { raw } : {}),
  };
}

export function mapEpisodeTimeline(w: Schemas['DeliveryEpisodeTimeline']): EpisodeTimeline {
  return { record: mapEpisodeRecordView(w.record), events: w.events.map(mapTimelineEvent) };
}

// --- app → wire ------------------------------------------------------------

export function toResearchInputWire(app: ResearchInput): Schemas['DeliveryResearchInput'] {
  return { sources: app.sources.map((s) => ({ title: s.title, content: s.content })) };
}

// --- app → wire: ordinal encoders (mechanical — sourced from enums.gen.ts) --

export function artifactKindToOrdinal(kind: ArtifactKindFull): Schemas['DeliveryArtifactKind'] {
  return ARTIFACT_KIND_APP_TO_ORDINAL[kind] as Schemas['DeliveryArtifactKind'];
}

export function reviewDecisionToOrdinal(
  decision: ReviewDecision
): Schemas['DeliveryReviewDecision'] {
  return REVIEW_DECISION_APP_TO_ORDINAL[decision] as Schemas['DeliveryReviewDecision'];
}

export function sdpDecisionToOrdinal(decision: SDPDecision): Schemas['DeliverySDPDecision'] {
  return SDP_DECISION_APP_TO_ORDINAL[decision] as Schemas['DeliverySDPDecision'];
}

export function overrideKindToOrdinal(kind: OverrideKind): Schemas['DeliveryOverrideKind'] {
  return OVERRIDE_KIND_APP_TO_ORDINAL[kind] as Schemas['DeliveryOverrideKind'];
}

export function phaseDecisionToOrdinal(decision: PhaseDecision): Schemas['DeliveryPhaseDecision'] {
  return PHASE_DECISION_APP_TO_ORDINAL[decision] as Schemas['DeliveryPhaseDecision'];
}

/** OperationsDesiredStateReason ordinals. */
export const REASON_DEPLOY_AFTER_CONSTRUCTION =
  DESIRED_STATE_REASON_APP_TO_ORDINAL.deployAfterConstruction as Schemas['OperationsDesiredStateReason'];
export const REASON_OPERATOR =
  DESIRED_STATE_REASON_APP_TO_ORDINAL.operator as Schemas['OperationsDesiredStateReason'];

/** OperationsPatchKind ordinals. */
export const PATCH_FULL_BUNDLE =
  PATCH_KIND_APP_TO_ORDINAL.fullBundle as Schemas['OperationsPatchKind'];
export const PATCH_SCALE = PATCH_KIND_APP_TO_ORDINAL.scale as Schemas['OperationsPatchKind'];
export const PATCH_POLICY = PATCH_KIND_APP_TO_ORDINAL.policy as Schemas['OperationsPatchKind'];
