/**
 * How the test plan's scenario view READS one projected scenario — pure, so the
 * reading is tested without a renderer (node:test cannot load `.tsx`).
 *
 * The founder's finding on the first plan view: one call edge and a long id
 * "doesn't tell me nothing about the input/output/expectations or the context",
 * and it was wrong besides — every stimulus was drawn from a "Test harness" in
 * the Clients lane into the component pinned to the Managers lane, whatever its
 * layer and whoever really calls it. A scenario is a PATH through a use case's
 * activity diagram (spec §2.3) whose stimuli into this component (§2.4, A1) each
 * have a real caller (`InputEv.From`: an actor, a component, a timer), a contract
 * op, bound inputs, an expectation, and the outputs / states the path says must
 * be observable after it. Everything here is read off committed data:
 *
 *   header   the use case's name, trigger, actors and the guards the path takes
 *   path     the nodes and edges it walks on the use case's own diagram, for
 *            ActivityFlow's highlight
 *   stimuli  one row per stimulus: caller → component.op as its principal (and
 *            the `via` alternatives, A4), the contract's params with the lowered
 *            arguments (a literal, or `← s1.result.listId` read from an earlier
 *            result), the expectation, the replies to actors (sequencing only),
 *            the probes that read the step's effect (differential marked) and a
 *            browser step's gestures and what the user sees
 *   plan     the scenario's own lowered setup calls, environment steps, browser
 *            entry and derived skip, read as sentences
 *   chain    the use case's own dynamic view restricted to the path, in path
 *            order: real participants in their real layers (the committed system
 *            model), the stimulus edges marked for status, detail and landing
 */
import type {
  C4Component,
  DynamicViewModel,
  PersonView,
  SequencedCall,
} from '../../../contracts/adapters';
import type {
  ActivityDiagram,
  ArgView,
  DerivedSkipView,
  EnvStepView,
  ExpectView,
  ActivityNode,
  Layer,
  LoweredCallView,
  LoweredUIView,
  ProbeView,
  ScenarioStimulusView,
  ScenarioView,
  ServiceContract,
  ServiceContracts,
  LoweredStepView,
  System,
  UIGestureView,
  UIObservationView,
  UseCase,
  UseCaseDecision,
} from '../../../contracts/types';
import type { StepDetail, StepStatus } from '../../flow/DynamicViewFlow';
import { valueSummary } from '../primitives/valueTree.ts';
import { altLabelsForStep } from '../../../contracts/realization.ts';
import { assertNever } from '../../../contracts/exhaustive.ts';

/** The committed models the reading joins against (any may be absent). */
export interface ScenarioContext {
  system: System | undefined;
  decisions: readonly UseCaseDecision[];
  contracts: ServiceContracts | undefined;
}

/** Who stands at one end of a stimulus. */
export interface Party {
  /** The id as the model writes it ('' for an un-called time event). */
  id: string;
  name: string;
  kind: 'actor' | 'component' | 'timer' | 'unknown';
  /** The committed layer, for a component. */
  layer?: Layer;
}

export interface GuardTaken {
  at: string;
  atLabel: string;
  guard: string;
}

export interface ScenarioHeader {
  useCaseId: string;
  useCaseName: string;
  /** The use case's index in the committed decisions (comment anchors), -1 when absent. */
  useCaseIndex: number;
  /** n of the `-P<n>` id suffix; 0 when the id carries none. */
  pathNumber: number;
  /** 'Client action' | 'Timer' | 'Bus message' | '' (no use case). */
  trigger: string;
  /** The label of the node the path enters by (its first non-start node). */
  entry: string;
  actors: string[];
  guards: GuardTaken[];
  /** Path nodes, excluding the start / end pseudo-nodes. */
  steps: number;
}

export type StimulusKind = 'actor input' | 'component call' | 'time event' | 'decision';

/**
 * A reply: a payload-free event the system addresses to an actor at a sendSignal node. It is a
 * sequencing fact only (test-plan rulings): what the actor is shown is a browser step's observations,
 * what the step changed is its probes.
 */
export interface ReplyRow {
  /** The sendSignal node id. */
  node: string;
  /** The node's label. */
  text: string;
  /** The addressed actor's name ('' when none). */
  to: string;
  /** No component call lies between the asking stimulus and this reply. */
  immediate: boolean;
}

/** Who a reply is addressed to, and that it is immediate: "Operator (immediate)". */
export function replyAddressee(r: Pick<ReplyRow, 'to' | 'immediate'>): string {
  return `${r.to}${r.immediate ? ' (immediate)' : ''}`;
}

/** How a reply reads: "replies to Operator (immediate)". */
export function replyText(r: Pick<ReplyRow, 'to' | 'immediate'>): string {
  return `replies to ${replyAddressee(r)}`;
}

/**
 * What a param is given: the lowered argument (a literal or a ref); `omitted` when the lowered step
 * gives the param none (the fill omits it); `unbound` when no plan lowers the step at all.
 */
export type InputValue = ArgView | { kind: 'omitted' } | { kind: 'unbound' };

export interface InputRow {
  name: string;
  /** The contract param type ('' when the contract does not state it). */
  type: string;
  value: InputValue;
}

/** A lowered argument as a reader says it: a literal's value, a ref as `← <the result it reads>`. */
export function argValueText(a: ArgView): string {
  switch (a.kind) {
    case 'literal':
      return a.value;
    case 'ref':
      return `← ${a.ref}`;
    default:
      return assertNever(a);
  }
}

/** What an input row is given, as a reader says it. */
export function inputValueText(i: Pick<InputRow, 'value'>): string {
  const v = i.value;
  switch (v.kind) {
    case 'literal':
    case 'ref':
      return argValueText(v);
    case 'omitted':
      return 'omitted';
    case 'unbound':
      return 'not bound yet';
    default:
      return assertNever(v);
  }
}

/** Who a call runs as, appended to its name: " as member"; '' when it runs as no principal. */
function asText(principal: string): string {
  return principal.length > 0 ? ` as ${principal}` : '';
}

/** A setup call as a reader says it: `listAccess.CreateList as owner`. */
export function setupCallText(c: Pick<LoweredCallView, 'component' | 'operation' | 'as'>): string {
  return `${c.component}.${c.operation}${asText(c.as)}`;
}

/** A probe as a reader says it: `listAccess.GetList as member`. */
export function probeText(p: Pick<ProbeView, 'component' | 'operation' | 'as'>): string {
  return `${p.component}.${p.operation}${asText(p.as)}`;
}

/** Whether a probe is read before the step as well as after it. */
export function differentialText(p: Pick<ProbeView, 'differential'>): string {
  return p.differential
    ? 'differential: read before the step too; its answer must not already hold then'
    : 'read after the step only';
}

/**
 * Why the platform does not run a scenario. Incomplete says the platform's own bounded reason
 * (testplan.Incomplete.Reason, the one the generated test skips with), never a local copy.
 */
export function skipText(s: DerivedSkipView): string {
  switch (s.kind) {
    case 'waitsOn':
      return `skipped until ${s.blocking}`;
    case 'noHost':
      return `skipped: no ${s.capability} host`;
    case 'incomplete':
      return s.reason;
    default:
      return assertNever(s);
  }
}

/** The longer reading of a skip: what it is waiting for, said once below the chip. */
export function skipDetail(s: DerivedSkipView): string {
  switch (s.kind) {
    case 'waitsOn':
      return `It calls ${s.component}, whose building activity ${s.blocking} has not integrated yet; the scenario runs once it does.`;
    case 'noHost':
      return `The harness cannot run it through ${s.surface}: it has no ${s.capability}.`;
    case 'incomplete':
      return `The committed fill leaves ${String(s.holes.length)} ${s.holes.length === 1 ? 'hole' : 'holes'} of this scenario unanswered; it runs once the plan answers them.`;
    default:
      return assertNever(s);
  }
}

/** An environment step, as a reader says it; a sticky failure says it holds from then on. */
export function envStepText(e: EnvStepView): string {
  switch (e.kind) {
    case 'advanceClock':
      return `advance the clock by ${e.duration}`;
    case 'failNext':
      return e.every
        ? `every call of ${e.component}.${e.operation} fails with ${e.code}, from now on (sticky)`
        : `the next call of ${e.component}.${e.operation} fails with ${e.code}`;
    default:
      return assertNever(e);
  }
}

/** A browser gesture, as a reader says it: `fill new-todo with “Milk”`, `click add`. */
export function gestureText(g: UIGestureView): string {
  switch (g.action) {
    case 'navigate':
      return `navigate to ${g.target}`;
    case 'click':
    case 'dblclick':
    case 'check':
    case 'uncheck':
    case 'hover':
      return `${g.action} ${g.target}`;
    case 'fill':
      return g.value.length > 0 ? `fill ${g.target} with “${g.value}”` : `clear ${g.target}`;
    case 'press':
      return `press “${g.value}” on ${g.target}`;
    case 'select':
      return `select “${g.value}” in ${g.target}`;
    default:
      return assertNever(g.action);
  }
}

/** The marks an observation carries: asserted right after the gesture, part of the final page. */
function observationMarks(o: UIObservationView): string {
  return [o.immediate ? 'immediate' : '', o.final === true ? 'final page' : '']
    .filter((m) => m.length > 0)
    .map((m) => ` · ${m}`)
    .join('');
}

/** What the user must see, as a reader says it, marked immediate and final page. */
export function observationText(o: UIObservationView): string {
  return `${observedText(o)}${observationMarks(o)}`;
}

/** What one observation asserts, by its kind. */
function observedText(o: UIObservationView): string {
  switch (o.observable) {
    case 'visible':
    case 'hidden':
    case 'absent':
    case 'checked':
    case 'unchecked':
    case 'enabled':
    case 'disabled':
    case 'focused':
      return `${o.target} is ${o.observable}`;
    case 'text':
      return o.value.length > 0 ? `${o.target} text is “${o.value}”` : `${o.target} holds no text`;
    case 'value':
      return o.value.length > 0 ? `${o.target} value is “${o.value}”` : `${o.target} is empty`;
    case 'count':
      return `${o.target} shows ${o.value}`;
    case 'url':
      return `the page is at ${o.value}`;
    default:
      return assertNever(o.observable);
  }
}

/** A browser scenario's generated precondition: the route it opens first. */
export function entryText(entry: string): string {
  return `opens ${entry} before the first step`;
}

export type ExpectRow =
  | ExpectView
  /** the step is not bound at all. */
  | { kind: 'missing' }
  /** the step states no outcome of its own (a browser step: the page shows it). */
  | { kind: 'none' };

/**
 * An expectation as a reader says it: the value a `returns` expects, `fails with <code>` ('any
 * error' while the contract names no code), or `succeeds`. A closed switch, so a new variant fails
 * the typecheck here.
 */
export function expectText(e: ExpectView): string {
  switch (e.kind) {
    case 'returns':
      return e.value;
    case 'fails':
      return `fails with ${e.code.length > 0 ? e.code : 'any error'}`;
    case 'succeeds':
      return 'succeeds';
    default:
      return assertNever(e);
  }
}

export interface StimulusRow {
  seq: number;
  node: string;
  nodeLabel: string;
  kind: StimulusKind;
  caller: Party;
  /** The OTHER callers of an alt group collapsed onto this stimulus (A4). */
  via: Party[];
  target: Party;
  /** The contract op ('' when neither the projection nor the binding resolves one). */
  op: string;
  /** The principal key the step runs as ('' for none, or when no plan lowers it). */
  principal: string;
  guard: string;
  inputs: InputRow[];
  /** The op's result type off the contract signature ('' when unknown / void). */
  resultType: string;
  expect: ExpectRow;
  /** The replies the path sends to an actor after this stimulus. */
  replies: ReplyRow[];
  /** The probes that read the step's effect, in the plan's order. */
  probes: ProbeView[];
  /** A browser step's gestures and what the user sees; undefined on any other step. */
  ui: LoweredUIView | undefined;
  bound: boolean;
  skipped: boolean;
  /** The binding fields still owed, human-readable ([] = complete). */
  missing: string[];
}

export interface ScenarioChain {
  dv: DynamicViewModel;
  /** The system component the scenario is projected onto (the lit node). */
  focalComponentId: string | undefined;
  /** edge seq → stimulus seq, for every edge that IS a stimulus (via alternatives included). */
  stimulusByEdgeSeq: Map<number, number>;
  /** stimulus seq → 0-based edge index the step-through lands on. */
  edgeIndexByStimulus: Map<number, number>;
  statusBySeq: Map<number, StepStatus>;
  detailBySeq: Map<number, StepDetail>;
}

export interface ScenarioPresentation {
  header: ScenarioHeader;
  pickerLabel: string;
  path: { visitedNodes: Set<string>; visitedEdges: Set<string> };
  stimuli: StimulusRow[];
  chain: ScenarioChain;
}

/** framework-go/scenario.Normalize: lower-case letters and digits only. */
export function normalizeId(id: string): string {
  return id.toLowerCase().replace(/[^\p{L}\p{N}]/gu, '');
}

const TRIGGERS: Record<string, string> = {
  clientAction: 'Client action',
  timer: 'Timer',
  busMessage: 'Bus message',
};

/** The contract's layer string ("Engine", "ResourceAccess") as the model's Layer. */
function contractLayer(layer: string): Layer | undefined {
  const l = (layer[0] ?? '').toLowerCase() + layer.slice(1);
  switch (l) {
    case 'client':
    case 'manager':
    case 'engine':
    case 'resourceAccess':
    case 'resource':
    case 'utility':
      return l;
    default:
      return undefined;
  }
}

/** "reviewEngine" → "Review Engine" (a contract key with no system component). */
function humanize(key: string): string {
  const spaced = key.replace(/([a-z0-9])([A-Z])/g, '$1 $2');
  return spaced.length > 0 ? (spaced[0]?.toUpperCase() ?? '') + spaced.slice(1) : spaced;
}

/** The use case a scenario walks, its committed index, and the diagram it walks. */
function findUseCase(
  ctx: ScenarioContext,
  id: string
): { uc: UseCase | undefined; index: number; diagram: ActivityDiagram | undefined } {
  const index = ctx.decisions.findIndex((d) => d.useCase.id === id);
  const uc = ctx.decisions[index]?.useCase;
  let diagram = uc?.activity ?? undefined;
  if ((diagram?.nodes ?? []).length === 0 && uc?.variationOf != null) {
    diagram =
      ctx.decisions.find((d) => d.useCase.id === uc.variationOf)?.useCase.activity ?? undefined;
  }
  return { uc, index, diagram };
}

/** The contract key a (normalized) component id names, if any. */
function contractKeyFor(ctx: ScenarioContext, id: string): string | undefined {
  const n = normalizeId(id);
  return Object.keys(ctx.contracts ?? {}).find((k) => normalizeId(k) === n);
}

/**
 * The key the component's test plan is committed under (`testPlan[<key>]`): its
 * contract key. An activity names its component kebab ("review-engine"); the
 * plan, its bindings and every comment anchored in it are keyed camel
 * ("reviewEngine"). Falls back to the id as given when no contract matches.
 */
export function planKeyFor(contracts: ServiceContracts | undefined, component: string): string {
  return contractKeyFor({ system: undefined, decisions: [], contracts }, component) ?? component;
}

type SystemComponent = NonNullable<System['components']>[number];

function systemComponent(ctx: ScenarioContext, id: string): SystemComponent | undefined {
  const comps = ctx.system?.components ?? [];
  const exact = comps.find((c) => c.id === id);
  if (exact !== undefined) return exact;
  const n = normalizeId(id);
  return comps.find(
    (c) => normalizeId(c.id) === n || (c.contractKey != null && normalizeId(c.contractKey) === n)
  );
}

/**
 * One end of a stimulus, by the id the model writes. A contract key that is a
 * FACET of another component's contract (activityExecutionAccess on
 * projectStateAccess) resolves to the owning component, named with the facet.
 */
function resolveParty(ctx: ScenarioContext, uc: UseCase | undefined, id: string): Party {
  if (id.length === 0) return { id, name: 'Timer', kind: 'timer' };
  const actor = (uc?.actors ?? []).find((a) => a.id === id);
  if (actor !== undefined) return { id, name: actor.role, kind: 'actor' };
  const comp = systemComponent(ctx, id);
  if (comp !== undefined)
    return { id: comp.id, name: comp.name, kind: 'component', layer: comp.layer };
  const key = contractKeyFor(ctx, id);
  const contract: ServiceContract | undefined =
    key !== undefined ? ctx.contracts?.[key] : undefined;
  if (key !== undefined && contract !== undefined) {
    const owner = contract.component !== key ? systemComponent(ctx, contract.component) : undefined;
    if (owner !== undefined) {
      return {
        id: owner.id,
        name: `${owner.name} · ${key}`,
        kind: 'component',
        layer: owner.layer,
      };
    }
    const layer = contractLayer(contract.layer);
    return {
      id: key,
      name: humanize(key),
      kind: 'component',
      ...(layer !== undefined ? { layer } : {}),
    };
  }
  return { id, name: id, kind: 'unknown' };
}

function stimulusKind(kind: string): StimulusKind {
  if (kind === 'call') return 'component call';
  if (kind === 'timeEvent') return 'time event';
  if (kind === 'decision' || kind === 'switch') return 'decision';
  return 'actor input';
}

/** Splits a comma list at paren/bracket depth 0. */
function splitTop(s: string): string[] {
  const out: string[] = [];
  let depth = 0;
  let cur = '';
  for (const ch of s) {
    if (ch === '(' || ch === '[' || ch === '{') depth++;
    if (ch === ')' || ch === ']' || ch === '}') depth--;
    if (ch === ',' && depth === 0) {
      out.push(cur.trim());
      cur = '';
    } else {
      cur += ch;
    }
  }
  if (cur.trim().length > 0) out.push(cur.trim());
  return out;
}

/** An op's params (name + type) and result type, read off its signature. */
function opSignature(
  contract: ServiceContract | undefined,
  op: string
): { params: { name: string; type: string }[]; result: string } | undefined {
  if (contract === undefined || op.length === 0) return undefined;
  const found = (contract.ops ?? []).find((o) => o.signature.trim().startsWith(`${op}(`));
  if (found === undefined) return undefined;
  const sig = found.signature.trim();
  const open = sig.indexOf('(');
  let depth = 0;
  let close = -1;
  for (let i = open; i < sig.length; i++) {
    if (sig[i] === '(') depth++;
    if (sig[i] === ')') depth--;
    if (depth === 0) {
      close = i;
      break;
    }
  }
  const params = splitTop(sig.slice(open + 1, close < 0 ? sig.length : close))
    .map((p) => {
      const colon = p.indexOf(':');
      return colon < 0
        ? { name: p, type: '' }
        : { name: p.slice(0, colon).trim(), type: p.slice(colon + 1).trim() };
    })
    .filter((p) => p.name.length > 0 && p.type !== 'context.Context');
  const arrow = sig.indexOf('→', close);
  let ret = arrow < 0 ? '' : sig.slice(arrow + 1).trim();
  if (ret.startsWith('(') && ret.endsWith(')')) ret = ret.slice(1, -1);
  const result = splitTop(ret).filter((r) => !/(^|\.)error$/i.test(r) && !r.endsWith('Error'));
  return { params, result: result.join(', ') };
}

/** What a diagram node says, as one line. */
function nodeExpectationText(n: ActivityNode | undefined, id: string): string {
  if (n === undefined) return id;
  return n.label.length > 0 ? n.label : id;
}

function stimulusRow(
  s: ScenarioView,
  st: ScenarioStimulusView,
  ctx: ScenarioContext,
  uc: UseCase | undefined,
  nodes: Map<string, ActivityNode>
): StimulusRow {
  const skipped = s.lowered?.skip !== undefined;
  const step = skipped ? undefined : s.lowered?.steps.find((x) => x.seq === st.seq);
  const bound = step !== undefined;
  const caller = resolveParty(ctx, uc, st.input.from);
  const via = st.input.via.filter((v) => v !== st.input.from).map((v) => resolveParty(ctx, uc, v));
  const target = resolveParty(ctx, uc, st.input.to);
  const op = st.input.op.length > 0 ? st.input.op : (step?.operation ?? '');
  const key = contractKeyFor(ctx, st.input.to);
  const sig = opSignature(key !== undefined ? ctx.contracts?.[key] : undefined, op);

  const args = step?.inputs ?? [];
  // A param can be given SEVERAL times. Every argument is kept, numbered in order
  // ("action 1", "action 2"…); keeping only the first silently dropped the rest.
  const inputs: InputRow[] = [];
  const named = (name: string, type: string): void => {
    const given = args.filter((a) => a.name === name);
    if (given.length <= 1) {
      const a = given[0];
      inputs.push({
        name,
        type,
        value: a ?? (step === undefined ? { kind: 'unbound' } : { kind: 'omitted' }),
      });
      return;
    }
    given.forEach((a, k) => {
      inputs.push({ name: `${name} ${String(k + 1)}`, type, value: a });
    });
  };
  for (const p of sig?.params ?? []) named(p.name, p.type);
  const seen = new Set((sig?.params ?? []).map((p) => p.name));
  for (const a of args) {
    if (seen.has(a.name)) continue;
    seen.add(a.name);
    named(a.name, '');
  }

  // Only a browser step states no outcome of its own (the page shows it). Any other step without
  // an expect (an operation the stimulus does not resolve) still owes one.
  const expect: ExpectRow =
    step?.expect ?? (step?.ui !== undefined ? { kind: 'none' } : { kind: 'missing' });

  const replies: ReplyRow[] = st.replies.map((r) => ({
    node: r.node,
    text: nodeExpectationText(nodes.get(r.node), r.node),
    to: r.to.length > 0 ? resolveParty(ctx, uc, r.to).name : '',
    immediate: r.immediate,
  }));

  // A lowered step's holes are answered (the record refuses an unanswered one, and an incomplete
  // committed fill is a skip). What can still be owed is the plan or the step itself, an operation
  // the stimulus does not resolve, and the outcome of a non-browser step that states none.
  const missing: string[] = [];
  if (!skipped) {
    if (step === undefined)
      missing.push(s.lowered === undefined ? 'plan' : `step ${String(st.seq)}`);
    if (op.length === 0) missing.push('operation');
    if (expect.kind === 'missing') missing.push('expected result or error');
  }

  return {
    seq: st.seq,
    node: st.node,
    nodeLabel: nodes.get(st.node)?.label ?? st.node,
    kind: stimulusKind(st.input.kind),
    caller,
    via,
    target,
    op,
    principal: step?.principal ?? '',
    guard: st.input.guard,
    inputs,
    resultType: sig?.result ?? '',
    expect,
    replies,
    probes: step?.probes ?? [],
    ui: step?.ui,
    bound,
    skipped,
    missing,
  };
}

/** The call provenance `<useCase>/<node>/<callIndex>[.<k>]`, parsed. */
function parseCall(call: string): { node: string; index: number } | undefined {
  const m = /\/([^/]+)\/(\d+)(?:\.\d+)?$/.exec(call);
  if (m === null) return undefined;
  return { node: m[1] ?? '', index: Number(m[2]) };
}

/** One stimulus waiting to be placed on the chain: its row, and the realized
 *  call (index into the node's CallStep) it rides, if any. */
interface Pending {
  row: StimulusRow;
  index: number | undefined;
}

const TIMER_PERSON: PersonView = { id: 'time-event', role: 'Timer' };

/** The step caption's plain reading of an expectation: a returns value said as one line. */
function summarizeExpect(e: ExpectView): ExpectView {
  switch (e.kind) {
    case 'returns':
      return { kind: 'returns', value: valueSummary(e.value) };
    case 'fails':
    case 'succeeds':
      return e;
    default:
      return assertNever(e);
  }
}

function stepDetail(row: StimulusRow, step: LoweredStepView | undefined): StepDetail {
  const proves = row.replies.map((r) => `${r.text} → ${replyAddressee(r)}`);
  const expect = step?.expect;
  return {
    // The step caption is plain text: each value is said as one readable line,
    // never the harness's JSON (valueTree.valueSummary).
    // Numbered where a name repeats (a UI action sequence), so every value shows once.
    inputs: (step?.inputs ?? []).map((a, k, all) => ({
      name:
        all.filter((x) => x.name === a.name).length > 1
          ? `${a.name} ${String(all.slice(0, k + 1).filter((x) => x.name === a.name).length)}`
          : a.name,
      value: a.kind === 'literal' ? valueSummary(a.value) : argValueText(a),
    })),
    ...(expect !== undefined ? { expect: summarizeExpect(expect) } : {}),
    ...(proves.length > 0 ? { assertion: proves.join(' · ') } : {}),
  };
}

function buildChain(
  s: ScenarioView,
  rows: readonly StimulusRow[],
  ctx: ScenarioContext,
  uc: UseCase | undefined,
  nodes: Map<string, ActivityNode>,
  focal: Party
): ScenarioChain {
  const view = (ctx.system?.dynamicViews ?? []).find((v) => v.useCaseId === s.useCase);
  const stepsByNode = new Map((view?.steps ?? []).map((st) => [st.activityNodeId, st]));

  // The stimuli that ride a realized call, by node, and those that do not.
  const byNode = new Map<string, Pending[]>();
  for (const [i, st] of s.stimuli.entries()) {
    const row = rows[i];
    if (row === undefined) continue;
    const parsed = parseCall(st.input.call);
    const realized =
      view !== undefined &&
      parsed?.node === st.node &&
      stepsByNode.get(st.node)?.calls?.[parsed.index] !== undefined
        ? parsed.index
        : undefined;
    const list = byNode.get(st.node) ?? [];
    list.push({ row, index: realized });
    byNode.set(st.node, list);
  }

  type Raw = Omit<SequencedCall, 'seq'> & { stimulus?: number };
  const raw: Raw[] = [];
  const synth = (row: StimulusRow, node: string): Raw => ({
    from: row.caller.kind === 'timer' ? TIMER_PERSON.id : row.caller.id,
    to: row.target.id,
    mode: 'sync',
    label: row.op.length > 0 ? `${row.op}()` : '(operation unresolved)',
    stepNodeId: node,
    stepLabel: nodes.get(node)?.label ?? node,
    callInStep: 1,
    callsInStep: 1,
    stimulus: row.seq,
  });

  // A loop is unrolled once, so a node may recur: each visit takes the stimuli
  // left for that node in order (a node's stimuli land on its FIRST visit — the
  // projection emits them per visit in the same order, so this pairs them).
  const consumed = new Map<string, number>();
  const pathNodes = view === undefined ? s.stimuli.map((st) => st.node) : s.path;
  const seenNode = new Set<string>();
  for (const nodeId of pathNodes) {
    if (view === undefined && seenNode.has(nodeId)) continue;
    seenNode.add(nodeId);
    const pending = byNode.get(nodeId) ?? [];
    const visit = consumed.get(nodeId) ?? 0;
    consumed.set(nodeId, visit + 1);
    // the stimuli of THIS visit: on a node visited once (the elementary path) all of them
    const mine = visit === 0 ? pending : [];
    for (const p of mine) if (p.index === undefined) raw.push(synth(p.row, nodeId));
    if (view === undefined) continue;
    const calls = stepsByNode.get(nodeId)?.calls ?? [];
    const alts = altLabelsForStep(calls);
    calls.forEach((c, i) => {
      const direct = mine.find((p) => p.index === i);
      // an alt alternative into the same callee is the same stimulus (A4)
      let stimulus = direct?.row.seq;
      if (stimulus === undefined && c.alt != null && c.alt.length > 0) {
        for (const p of mine) {
          const head = p.index !== undefined ? calls[p.index] : undefined;
          if (head?.alt === c.alt && normalizeId(head.to) === normalizeId(c.to)) {
            stimulus = p.row.seq;
          }
        }
      }
      const altLabel = alts[i];
      raw.push({
        from: c.from,
        to: c.to,
        mode: c.mode,
        label: c.label,
        stepNodeId: nodeId,
        stepLabel: nodes.get(nodeId)?.label ?? nodeId,
        callInStep: i + 1,
        callsInStep: calls.length,
        ...(altLabel !== undefined ? { altLabel } : {}),
        ...(stimulus !== undefined ? { stimulus } : {}),
      });
    });
  }

  // Participants: system components in their committed layers; the use case's
  // actors (and a timer) as people; anything else is surfaced, never dropped.
  const participants: C4Component[] = [];
  const persons: PersonView[] = [];
  const unresolved: string[] = [];
  const placed = new Set<string>();
  const place = (id: string): void => {
    if (placed.has(id)) return;
    placed.add(id);
    if (id === TIMER_PERSON.id) {
      persons.push(TIMER_PERSON);
      return;
    }
    const party = resolveParty(ctx, uc, id);
    if (party.kind === 'actor') persons.push({ id, role: party.name });
    else if (party.kind === 'component' && party.layer !== undefined) {
      const comp = systemComponent(ctx, id);
      participants.push({
        id,
        name: comp?.name ?? party.name,
        kind: comp?.kind ?? party.layer,
        layer: party.layer,
        encapsulates: '',
        encapsulatesVolatilities: [],
        contractKey: comp?.contractKey ?? '',
      });
    } else unresolved.push(id);
  };
  for (const r of raw) {
    place(r.from);
    place(r.to);
  }

  const edges: SequencedCall[] = [];
  const stimulusByEdgeSeq = new Map<number, number>();
  const edgeIndexByStimulus = new Map<number, number>();
  const statusBySeq = new Map<number, StepStatus>();
  const detailBySeq = new Map<number, StepDetail>();
  const rowBySeq = new Map(rows.map((r) => [r.seq, r]));
  raw.forEach((r, i) => {
    const { stimulus, ...call } = r;
    const seq = i + 1;
    edges.push({ ...call, seq });
    if (stimulus === undefined) return;
    const row = rowBySeq.get(stimulus);
    if (row === undefined) return;
    stimulusByEdgeSeq.set(seq, stimulus);
    if (!edgeIndexByStimulus.has(stimulus)) edgeIndexByStimulus.set(stimulus, i);
    statusBySeq.set(seq, row.bound || row.skipped ? 'planned' : 'red');
    const step = s.lowered?.steps.find((x) => x.seq === stimulus);
    detailBySeq.set(seq, stepDetail(row, row.skipped ? undefined : step));
  });

  const focalComponentId = placed.has(focal.id) ? focal.id : undefined;
  return {
    dv: { title: view?.title ?? s.title, participants, persons, edges, unresolved },
    focalComponentId,
    stimulusByEdgeSeq,
    edgeIndexByStimulus,
    statusBySeq,
    detailBySeq,
  };
}

export function presentScenario(
  s: ScenarioView,
  component: string,
  ctx: ScenarioContext
): ScenarioPresentation {
  const { uc, index, diagram } = findUseCase(ctx, s.useCase);
  const nodes = new Map((diagram?.nodes ?? []).map((n) => [n.id, n]));
  const name = uc?.name ?? s.useCase;
  const pathNumber = Number(/-P(\d+)$/.exec(s.id)?.[1] ?? '0');
  const guards: GuardTaken[] = s.guards.map((g) => ({
    at: g.at,
    atLabel: nodes.get(g.at)?.label ?? g.at,
    guard: g.guard,
  }));
  const entryId = s.path.find((id) => nodes.get(id)?.kind !== 'start') ?? '';
  const header: ScenarioHeader = {
    useCaseId: s.useCase,
    useCaseName: name,
    useCaseIndex: uc !== undefined ? index : -1,
    pathNumber,
    trigger: uc !== undefined ? (TRIGGERS[uc.trigger] ?? uc.trigger) : '',
    entry: nodes.get(entryId)?.label ?? entryId,
    actors: (uc?.actors ?? []).map((a) => a.role),
    guards,
    steps: s.path.filter((id) => {
      const k = nodes.get(id)?.kind;
      return k !== 'start' && k !== 'end';
    }).length,
  };
  const guardText = guards.map((g) => g.guard.replace(/^\[|\]$/g, '')).filter((g) => g.length > 0);
  const pickerLabel =
    name +
    (guardText.length > 0 ? ` — ${guardText.join(' · ')}` : '') +
    (pathNumber > 0 ? ` · path ${String(pathNumber)}` : '');

  const visitedNodes = new Set(s.path);
  const visitedEdges = new Set<string>();
  for (let i = 1; i < s.path.length; i++)
    visitedEdges.add(`${s.path[i - 1] ?? ''}-${s.path[i] ?? ''}`);

  const rows = s.stimuli.map((st) => stimulusRow(s, st, ctx, uc, nodes));
  const focal = resolveParty(ctx, uc, component);
  return {
    header,
    pickerLabel,
    path: { visitedNodes, visitedEdges },
    stimuli: rows,
    chain: buildChain(s, rows, ctx, uc, nodes, focal),
  };
}
