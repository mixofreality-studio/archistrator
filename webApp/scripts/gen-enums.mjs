/**
 * gen-enums — extract src/contracts/enums.gen.ts from the server's OpenAPI
 * document's `x-enum-varnames` (the Go const names backing each int/string
 * enum schema).
 *
 * Derivation rule (per enum, independently):
 *   1. Strip the schema's manager-namespace prefix (Billing / Delivery / Operations) to get
 *      the enum's local Go type name (e.g. `DeliveryArtifactKind` ->
 *      `ArtifactKind`). Stage 4a collapsed the three design/construction
 *      namespaces into one, `Delivery`, which is also why DEDUPE_GROUPS is empty:
 *      the enums that used to appear once per Manager now appear once, full stop.
 *   2. Split that local type name into PascalCase words (acronyms like `SDP`
 *      stay one word).
 *   3. For every contiguous run of those words (longest first), check whether
 *      it prefixes the varname. Strip the longest matching run, lowerFirst the
 *      remainder -> candidate app string.
 *
 * This reproduces webApp/src/contracts/enums.ts's hand tables exactly for most
 * enums (KindMission -> "mission", StageDrafting -> "drafting", etc.) but NOT
 * all — some hand tables intentionally collapse ordinals (e.g. PipelinePhase
 * folds Cancelled into "failed") or use a different casing convention (e.g.
 * AutoscalerMode keeps PascalCase "Auto"/"Manual"). Those are enumerated in
 * NON_MECHANICAL below with a reason; for them this generator emits ONLY the
 * raw Go varnames (ordinal-indexed), never a derived app string, so nobody
 * mistakes the derivation for the real (hand-maintained) mapping.
 *
 * DEDUPE_GROUPS folded enums whose enum+varnames arrays were byte-identical
 * across manager namespaces into ONE logical table. It is EMPTY since stage 4a —
 * one Manager publishes each enum exactly once — but the mechanism stays for the
 * next facet split.
 */
import yaml from 'js-yaml';

const MANAGER_PREFIXES = ['Billing', 'Delivery', 'Operations'];

/** Logical output name for each OAS schema name (post manager-prefix strip),
 * chosen to match the existing hand type name in src/contracts/types.ts where
 * one exists, for minimal import churn in Task 3. */
const OUTPUT_NAMES = {
  // Stage 4a: ONE Manager namespace, so each logical name has ONE source schema.
  //
  // Stage 4b2: ONE session-stage enum, and the SPA keeps calling it SessionStage. The
  // contract type is DesignArtifactSessionStage — the derived design-artifact view's own
  // four-member vocabulary (unknown / committed / withdrawn / draftFailed) — and it is
  // mapped onto the SPA's existing name so nothing downstream churns. Its Phase-2 twin,
  // DeliveryProjectSessionStage, is gone with the fold: the two rails were one rail, and
  // the only member that made the enums differ (StageAssemblingSDP) lost its producer in
  // 4b1. The derivation strips "Stage" (a whole-word run of "SessionStage") off each
  // varname, so the app strings stay committed/withdrawn/draftFailed as they were.
  DeliveryArtifactKind: 'ArtifactKind',
  DeliveryReviewDecision: 'ReviewDecision',
  DeliverySeverity: 'Severity',
  // Stage 4b3: DeliveryActiveRole and DeliveryActiveStep are GONE. Both were UNREFERENCED —
  // compile-probed in both Go modules and in the webApp typecheck, not grepped — and their
  // $defs went with the wave's one model edit, so an entry here could never match again.
  DeliveryDesignArtifactSessionStage: 'SessionStage',
  DeliverySDPDecision: 'SDPDecision',
  DeliveryPhase: 'ProjectPhase',
  DeliveryArtifactStage: 'ArtifactStage',
  DeliveryFailureReason: 'FailureReason',
  DeliveryActivityType: 'ActivityType',
  DeliveryActivityBuildStatus: 'ActivityBuildStatus',
  DeliveryActivityConstructionPhase: 'ActivityConstructionPhase',
  DeliveryCICheckState: 'CICheckState',
  DeliveryTestingVariant: 'TestingVariant',
  DeliveryConstructionStage: 'ConstructionStage',
  DeliveryOverrideKind: 'OverrideKind',
  DeliveryPhaseDecision: 'PhaseDecision',
  DeliveryPipelinePhase: 'PipelinePhase',
  // the activity experience's single read (QueryActivityView) — string-valued,
  // so the wire value IS the app string and there is no derivation to verify.
  DeliveryActivityViewState: 'ActivityViewState',
  DeliveryActivityTaskKind: 'ActivityTaskKind',
  DeliveryActivityTaskState: 'ActivityTaskState',
  DeliveryTaskRevisionOutcome: 'TaskRevisionOutcome',
  DeliveryTaskRevisionProvenance: 'TaskRevisionProvenance',
  // one reviewer's answer inside a persisted review round (stage 3); string-valued,
  // so the wire value IS the app string and there is no derivation to verify.
  DeliveryReviewVerdictKind: 'ReviewVerdictKind',
  // the twelve-op surface's own enums (stage 4a).
  DeliveryProjectRunState: 'ProjectRunState',
  DeliveryProjectViewKind: 'ProjectViewKind',
  OperationsAutoscaleAction: 'AutoscaleAction',
  OperationsAutoscalerMode: 'AutoscalerMode',
  // stage 4b3: the delinquency directive's three-value action, which replaced a non-pointer
  // bool whose zero value meant WITHDRAW on a façade that does no required-presence check.
  OperationsDelinquencyAction: 'DelinquencyAction',
  OperationsDesiredStateReason: 'DesiredStateReason',
  OperationsHealthState: 'HealthState',
  OperationsPatchKind: 'PatchKind',
  OperationsRuntimeStatusSeam: 'RuntimeStatusSeam',
  // episode capture-seam enums; new/unwired, no hand table to verify against.
  DeliveryEpisodeKind: 'EpisodeKind',
  DeliveryEpisodeOutcome: 'EpisodeOutcome',
  // operator notes on a construction row (plan B1.1); new/unwired, no hand table yet.
  DeliveryOperatorNoteKind: 'OperatorNoteKind',
  // billingManager's one client-exposed op, GetBillingCycle (view-a-billing-cycle).
  BillingRoutingDirective: 'RoutingDirective',
  // the PM coverage view's door cell, a sealed sum {kind, model}; string-valued, so the wire
  // value IS the discriminant the webApp switches on.
  DeliveryCoverageDoorKind: 'CoverageDoorKind',
  // a step's expectation, a sealed sum {kind, model} (returns | fails | succeeds); string-valued.
  DeliveryExpectViewKind: 'ExpectViewKind',
  // the lowered plan's sums, each {kind, model}; string-valued (Task 6.14): an argument (literal |
  // ref), an environment step (advanceClock | failNext), a derived skip (waitsOn | noHost | incomplete).
  DeliveryLoweredArgViewKind: 'LoweredArgViewKind',
  DeliveryEnvStepViewKind: 'EnvStepViewKind',
  DeliveryDerivedSkipViewKind: 'DerivedSkipViewKind',
  // a browser step's gesture and observation kinds on the lowered plan (Task 6.14): the UI dialect's.
  DeliveryUIActionKind: 'UIActionKind',
  DeliveryUIObservableKind: 'UIObservableKind',
};

/** Groups of OAS schema names known (verified by one-off comparison against
 * server/*.go iota order) to carry byte-identical enum + x-enum-varnames
 * arrays. Only the first member of each group is emitted; the rest are
 * asserted (at generation time) to still match, so drift trips a build error
 * instead of silently forking the tables.
 *
 * EMPTY since stage 4a. Every group here existed because ArtifactKind,
 * ReviewDecision, Severity, ActiveRole, ActiveStep, EpisodeKind and
 * EpisodeOutcome were published once per design/construction Manager. One
 * Manager publishes each exactly once, so the assertion has nothing to
 * compare — the fork it guarded against is now structurally impossible.
 * (Two of those seven, ActiveRole and ActiveStep, no longer exist at all:
 * stage 4b3's model edit deleted them as unreferenced.)
 * Keep the mechanism: it costs nothing and the next facet split will want it.
 *
 * WORTH KNOWING, because the mechanism is idle exactly where it would now help:
 * ActivityConstructionPhase is published TWICE in the model — by deliveryManager
 * and by projectStateAccess — but only the Manager namespaces reach the public
 * OAS, so the RA copy is invisible here and no assertion can compare them. The
 * thing that keeps the two in step is the Go side: deliverymanager.go casts the
 * RA ordinal onto the wire enum directly, so a member added to one and not the
 * other puts an ordinal on the wire that this file cannot name. Stage 4b3 added
 * completedNotLanded to BOTH for that reason. */
const DEDUPE_GROUPS = [];

/** Logical output names for which the mechanical derivation does NOT
 * reproduce webApp/src/contracts/enums.ts (or adapters.ts) exactly. Reason is
 * emitted as a header comment. These get raw-varname tables only. */
const NON_MECHANICAL = {
  ProjectSessionStage:
    'Since stage 4a the varnames carry a "Project" infix (ProjectStageDrafting, ...) — one ' +
    "Manager namespace publishes BOTH session-stage shapes and the projectDesign rail's " +
    'consts were prefixed to clear the collision (the ordinals differ, so they could not be ' +
    'folded). "ProjectStage" is not a whole-word run of the local type name ' +
    '"ProjectSessionStage", so nothing strips and the derivation falls through to the full ' +
    'lowerFirst varname ("projectStageDrafting"). enumMappings.ts keeps the short hand forms ' +
    '("drafting"/"assemblingSdp"/...). Not mechanically derivable.',
  PipelinePhase:
    'Mechanical derivation gives ordinal 5 (PipelineCancelled) -> "cancelled", but ' +
    'enums.ts pipelinePhaseFromOrdinal deliberately folds ordinal 5 into the same app ' +
    'value as ordinal 4 ("failed") — "the app has no distinct cancelled state". Deliberate ' +
    'product simplification, not a bug.',
  AutoscalerMode:
    'Mechanical derivation gives lowerCamel ("auto"/"manual"), but enums.ts ' +
    'autoscalerModeFromOrdinal returns PascalCase ("Auto"/"Manual"/"Unknown"). Casing ' +
    'convention diff, not a bug.',
  RuntimeStatusSeam:
    'Mechanical derivation gives ("unknown"/"pending"/"healthy"/"degraded"/"withdrawn"), ' +
    'but enums.ts runtimePhaseFromOrdinal returns PascalCase AND renames ordinal 2 ' +
    '(RuntimeStatusHealthy) to "Running". Casing + semantic rename, not a bug.',
  ActivityBuildStatus:
    'Mechanical derivation gives ("inConstruction"/"inReview"/"integrated"/"failed"), but ' +
    'enumMappings.ts buildStatusRowFromOrdinal returns kebab-case ("in-construction"/' +
    '"in-review"/"integrated"/"failed"). Every member now maps 1:1 — ordinal 3 (BuildFailed) ' +
    'is a TERMINAL row state of its own and is NO LONGER folded into "in-construction" — so ' +
    'the only remaining divergence is the kebab-case convention, not a bug.',
  CICheckState:
    'Mechanical derivation gives ("pending"/"success"/"failure"), but enums.ts ' +
    'ciStatusFromOrdinal returns ("in_progress"/"success"/"failed") — different words ' +
    'entirely for 2 of 3 members. Semantic naming diff, not a bug.',
  TestingVariant:
    'Local type name is "TestingVariant" but the Go consts use the short prefix "Test" ' +
    '(TestVariantHarness, ...) — "Test" is not a whole-word run of "TestingVariant", so no ' +
    'candidate strips and the mechanical derivation falls through to the full lowerFirst ' +
    'varname ("testVariantHarness"). enumMappings.ts testingVariantFromOrdinal instead returns ' +
    'short forms ("harness"/"perf"/"qaProcess"). Not mechanically derivable.',
};

/** Logical output names with no existing hand-table counterpart to verify
 * against (new/unwired enums). The mechanical derivation is emitted as
 * best-effort — internally consistent, but unverified against product code. */
const UNVERIFIED_MECHANICAL = new Set([
  'ProjectRunState',
  'ProjectViewKind',
  'FailureReason',
  'ActivityConstructionPhase',
  'DesiredStateReason',
  'HealthState',
  'PatchKind',
  'EpisodeKind',
  'EpisodeOutcome',
  'OperatorNoteKind',
  // stage 4b3: the delinquency directive. No hand table has ever named it — the field it
  // replaced was a bool — so the mechanical derivation is the only table there is.
  'DelinquencyAction',
  // billingManager.GetBillingCycle's routed outcome (NoAction | Charge; ordinal 1, the
  // retired payout arm, is tombstoned). New with the billing view; no hand table.
  'RoutingDirective',
  // the coverage view's door discriminant (client | none | pendingArchitecture): new, no hand table.
  'CoverageDoorKind',
  // the expectation's discriminant (returns | fails | succeeds): new, no hand table.
  'ExpectViewKind',
  // the lowered plan's discriminants (Task 6.14): new, no hand table.
  'LoweredArgViewKind',
  'EnvStepViewKind',
  'DerivedSkipViewKind',
  'UIActionKind',
  'UIObservableKind',
]);

function splitWords(name) {
  return name.match(/[A-Z]+(?=[A-Z][a-z0-9]|$)|[A-Z][a-z0-9]*|[a-z0-9]+/g) ?? [name];
}

function contiguousRuns(words) {
  const runs = new Set();
  for (let i = 0; i < words.length; i += 1) {
    for (let j = i + 1; j <= words.length; j += 1) {
      runs.add(words.slice(i, j).join(''));
    }
  }
  return [...runs].sort((a, b) => b.length - a.length);
}

function lowerFirst(s) {
  if (s.length === 0) return s;
  // Lowercase the LEADING UPPERCASE RUN, matching the Go wire-name convention for
  // initialisms ("UIDesign" → "uiDesign", "Service" → "service"). When the run's
  // last capital actually starts the next word (it is followed by a lowercase
  // letter), that capital is kept: only the initialism before it is lowercased.
  const run = /^[A-Z]+/.exec(s)?.[0] ?? '';
  if (run.length <= 1) return s.charAt(0).toLowerCase() + s.slice(1);
  const rest = s.slice(run.length);
  if (rest.length > 0 && /^[a-z]/.test(rest)) {
    return run.slice(0, -1).toLowerCase() + run.slice(-1) + rest;
  }
  return run.toLowerCase() + rest;
}

function deriveAppStrings(localName, varnames) {
  const candidates = contiguousRuns(splitWords(localName));
  return varnames.map((v) => {
    const hit = candidates.find((c) => v.startsWith(c) && v.length > c.length);
    return lowerFirst(hit ? v.slice(hit.length) : v);
  });
}

function stripManagerPrefix(schemaName) {
  const prefix = MANAGER_PREFIXES.find((p) => schemaName.startsWith(p));
  return prefix === undefined ? schemaName : schemaName.slice(prefix.length);
}

function tsIdent(varnames, quote = "'") {
  return varnames.map((v) => `${quote}${v}${quote}`).join(', ');
}

/**
 * The ordinal → varname table, indexed by the WIRE VALUE. A dense enum (0..n-1 in
 * order) aliases the varname array. A sparse one — `TestingVariant` is `[1, 2, 4]`
 * since its 0 and 3 were retired — gets a literal with `undefined` holes, so
 * `TABLE[1]` is the varname of value 1 and never the SECOND varname.
 */
function emitOrdinalTable(SNAKE, e) {
  const name = `${SNAKE}_ORDINAL_TO_GO_VARNAME`;
  const dense = e.values.every((v, i) => v === i);
  if (dense) {
    return `export const ${name}: readonly ${e.outputName}GoVarname[] = ${SNAKE}_GO_VARNAMES;\n`;
  }
  const max = Math.max(...e.values);
  const byValue = new Map(e.values.map((v, i) => [v, e.varnames[i]]));
  const cells = Array.from({ length: max + 1 }, (_, v) => {
    const varname = byValue.get(v);
    return varname === undefined ? 'undefined' : `'${varname}'`;
  });
  return (
    `// Sparse wire values (${e.values.join(', ')}): indexed by VALUE, with holes.\n` +
    `export const ${name}: readonly (${e.outputName}GoVarname | undefined)[] = [${cells.join(', ')}];\n`
  );
}

/**
 * The ordinal → app-string table, indexed by the WIRE VALUE like the varname table
 * (emitOrdinalTable): a dense enum aliases the app-string array, a sparse one —
 * `RoutingDirective` is `[0, 2]` — gets a literal with `undefined` holes.
 */
function emitOrdinalToApp(SNAKE, e, appStrings) {
  const name = `${SNAKE}_ORDINAL_TO_APP`;
  if (e.values.every((v, i) => v === i)) {
    return `export const ${name}: readonly ${e.outputName}[] = ${SNAKE}_APP_STRINGS;\n`;
  }
  const byValue = new Map(e.values.map((v, i) => [v, appStrings[i]]));
  const cells = Array.from({ length: Math.max(...e.values) + 1 }, (_, v) => {
    const app = byValue.get(v);
    return app === undefined ? 'undefined' : `'${app}'`;
  });
  return `export const ${name}: readonly (${e.outputName} | undefined)[] = [${cells.join(', ')}];\n`;
}

function emitConstArray(name, values, quote = "'") {
  return `export const ${name} = [${tsIdent(values, quote)}] as const;\n`;
}

/**
 * @param {string} oasSource raw openapi.yaml text (pre operationId-dedup —
 *   the enum schemas are unaffected by that rewrite)
 * @returns {string} the enums.gen.ts file contents
 */
export function generateEnumsModule(oasSource) {
  const doc = yaml.load(oasSource);
  const schemas = doc?.components?.schemas ?? {};

  const enumSchemas = Object.entries(schemas)
    .filter(([, s]) => s && typeof s === 'object' && Array.isArray(s['x-enum-varnames']))
    .map(([name, s]) => ({
      name,
      local: stripManagerPrefix(name),
      values: s.enum,
      varnames: s['x-enum-varnames'],
      isString: s.type === 'string',
    }))
    .sort((a, b) => a.name.localeCompare(b.name));

  // Fold dedupe groups into one entry (emitted under the first member), after
  // asserting every member of the group is still byte-identical.
  const byName = new Map(enumSchemas.map((e) => [e.name, e]));
  const suppressed = new Set();
  for (const group of DEDUPE_GROUPS) {
    const [first, ...rest] = group;
    const base = byName.get(first);
    if (base === undefined) {
      throw new Error(`gen-enums: dedupe group member missing from OAS: ${first}`);
    }
    for (const other of rest) {
      const cand = byName.get(other);
      if (cand === undefined) {
        throw new Error(`gen-enums: dedupe group member missing from OAS: ${other}`);
      }
      const same =
        JSON.stringify(cand.values) === JSON.stringify(base.values) &&
        JSON.stringify(cand.varnames) === JSON.stringify(base.varnames);
      if (!same) {
        throw new Error(
          `gen-enums: ${first} and ${other} were folded as duplicates but no longer match — ` +
            `split them back out in gen-enums.mjs (DEDUPE_GROUPS/OUTPUT_NAMES) and re-verify ` +
            `against src/contracts/enums.ts.`
        );
      }
      suppressed.add(other);
    }
  }

  const logical = enumSchemas
    .filter((e) => !suppressed.has(e.name))
    .map((e) => {
      const outputName = OUTPUT_NAMES[e.name];
      if (outputName === undefined) {
        throw new Error(
          `gen-enums: no OUTPUT_NAMES entry for new enum schema ${e.name} — add one ` +
            `(and classify it in NON_MECHANICAL / UNVERIFIED_MECHANICAL as appropriate).`
        );
      }
      const group = DEDUPE_GROUPS.find((g) => g[0] === e.name);
      return { ...e, outputName, sources: group ?? [e.name] };
    })
    .sort((a, b) => a.outputName.localeCompare(b.outputName));

  const blocks = logical.map((e) => emitBlock(e));

  const header = `// Code generated by gen-enums.mjs (webApp/scripts/gen-enums.mjs, invoked via
// npm run gen:api) from api/openapi.yaml x-enum-varnames. DO NOT EDIT.
//
// Every OpenAPI component schema carrying x-enum-varnames becomes one block
// below, and the "Sources:" line names the schema(s) it came from. Enums
// byte-identical across manager namespaces used to be folded into one logical
// table; since stage 4a one Manager publishes each enum exactly once, so every
// block has a single source. The dedup guard (DEDUPE_GROUPS, asserted
// byte-identical at generation time) lives in gen-enums.mjs, not here.
//
// Where the Go varname -> app-string derivation (strip the shared type-name
// prefix, lowerFirst the remainder) reproduces src/contracts/enums.ts's hand
// tables exactly, this file exports both the raw varnames and the derived
// app strings. Where it does NOT (a deliberate collapse/casing choice in the
// hand code, not a bug — see the NOTE on the block), this file exports ONLY
// the raw Go varnames; keep a small hand mapping for those.
`;

  return header + '\n' + blocks.join('\n');
}

function screamingSnake(name) {
  return name
    .replace(/([a-z0-9])([A-Z])/g, '$1_$2')
    .replace(/([A-Z]+)([A-Z][a-z])/g, '$1_$2')
    .toUpperCase();
}

function emitBlock(e) {
  const SNAKE = screamingSnake(e.outputName);
  const sourcesLine = `// Sources: ${e.sources.join(', ')}${e.sources.length > 1 ? ' (identical; folded)' : ''}`;
  const out = [
    `// --- ${e.outputName} ${'-'.repeat(Math.max(0, 68 - e.outputName.length))}`,
    sourcesLine,
  ];

  if (e.isString) {
    // String-valued enum: the wire value IS the app string already.
    out.push(
      '// String-valued enum — the wire value is already the app string (no ordinal indirection).'
    );
    out.push(emitConstArray(`${SNAKE}_VALUES`, e.values));
    out.push(`export type ${e.outputName} = (typeof ${SNAKE}_VALUES)[number];\n`);
    out.push(emitConstArray(`${SNAKE}_GO_VARNAMES`, e.varnames));
    return out.join('\n');
  }

  out.push(emitConstArray(`${SNAKE}_GO_VARNAMES`, e.varnames));
  out.push(`export type ${e.outputName}GoVarname = (typeof ${SNAKE}_GO_VARNAMES)[number];\n`);
  out.push(emitOrdinalTable(SNAKE, e));

  const nonMechanicalReason = NON_MECHANICAL[e.outputName];
  if (nonMechanicalReason !== undefined) {
    out.push(`// NOT mechanically derivable to an app string: ${nonMechanicalReason}`);
    return out.join('\n');
  }

  const appStrings = deriveAppStrings(e.local, e.varnames);
  if (UNVERIFIED_MECHANICAL.has(e.outputName)) {
    out.push(
      '// NOTE: no existing hand-authored app-string table to verify against (unwired/new ' +
        'enum) — derived mechanically, unverified.'
    );
  }
  out.push(emitConstArray(`${SNAKE}_APP_STRINGS`, appStrings));
  out.push(`export type ${e.outputName} = (typeof ${SNAKE}_APP_STRINGS)[number];\n`);
  out.push(emitOrdinalToApp(SNAKE, e, appStrings));
  // Keyed by the WIRE VALUE: a sparse enum's i-th app string is value e.values[i].
  const entries = appStrings.map((s, i) => `  ${s}: ${e.values[i]},`).join('\n');
  out.push(
    `export const ${SNAKE}_APP_TO_ORDINAL: Readonly<Record<${e.outputName}, number>> = {\n${entries}\n};`
  );
  return out.join('\n');
}
