/**
 * A DynamicViewModel (an ordered call chain — a system use-case sequence OR a
 * black-box test scenario) as a top-down layered C4 view with a Structurizr-style
 * STEP-THROUGH: participants are placed by Method layer (shared computeLayout, with
 * the row-label gutter and Utilities side bar), and the ordered calls are walked one
 * at a time. Each step highlights exactly one relationship (bold edge + glowing
 * endpoints, EVERY other participant muted to the static graph's hover opacity)
 * and surfaces that single call's text in a caption bar above the diagram — the
 * only place relationship labels appear. No call text sits on the lines.
 *
 * FRAGMENT MODE (`focusStepNodeId`, founder QA round 2): the walk can instead be
 * driven from outside by a use-case walkthrough. The chain then lights the whole
 * FRAGMENT its current activity step realizes — every call of that step at once —
 * and the internal Prev/Next paging gives way to a caption listing those calls.
 * The stepper lives on the other side of the split; this pane follows. A
 * call-less step's caption differentiates a real realization gap from a
 * by-design control-flow step using `focusStepKind` (founder QA round 3).
 *
 * THE TRAIL (founder QA round 4 — the architect's Playwright assessment): the
 * chain BUILDS as you walk. Three tiers, not two: the current fragment at full
 * strength with its global sequence number chipped onto each wire, the calls
 * already walked (`visitedSeqs`, derived from the walkthrough's breadcrumb) at a
 * mid tint, and the never-walked remainder held back (see EDGE DENSITY below for
 * what "held back" now means for a wire). So a call-less step no longer blanks
 * the canvas — it shows the chain so far, and only a start with nothing behind
 * it is dark. Parallel strands between one pair are fanned apart
 * (parallelEdges.ts) so stepping between two of them visibly moves, and a call
 * to a Utility draws a real edge: the static graph's no-lines-to-the-bar
 * convention does not belong in a call chain, where the call IS the content.
 *
 * EDGE DENSITY — the wires are FILTERED, not faded. Fading the remainder was the
 * original treatment and it cannot work, because opacity COMPOSITES: N strokes
 * overlapping in one corridor render as 1-(1-a)^N, so six ghosts crossing the
 * ResourceAccess row at 0.12 add up to 0.54 — a solid band drawn exactly where
 * the chain is densest and least readable. So the three tiers are now
 * current / a BOUNDED trail (TRAIL_LIMIT) / hidden, and THE TIER OWNS OPACITY in
 * both modes: a status tint may colour the current call's stroke and nothing
 * else. The NODES keep their own three tiers untouched (glow / visited / ghost),
 * which is what makes hiding wires safe — the system's shape stays fully legible
 * and only calls that have not happened yet leave the canvas.
 *
 * The camera fits ONCE to the whole diagram when the view changes (`resetKey`)
 * and never moves again while stepping — the founder does not want the canvas
 * panning/zooming per step, only muting; the self-paced step-through keeps its
 * own per-step recenter, its own two-tier muting, and the Utilities carve-out.
 *
 * Decoupled from the System envelope: callers pass a prebuilt `dv` (system views via
 * toDynamicView; test scenarios via testScenarioToDynamicView) plus a `resetKey`
 * that restarts the walk (and, in fragment mode, re-fits the camera) when the
 * selected view changes. An optional `statusBySeq` colours each call red (target /
 * failing) or green (passing) — the test views' own run status, or (Architecture)
 * the owning step's CC findings via callStatus.ts. Reuses the shared C4 node,
 * colours, decoration, legend and canvas chrome.
 *
 * CC VISIBILITY (Task 6, call-chain rollout): in fragment mode the FragmentBar's
 * tint chip names what it is ("CC checks · passing" / "CC checks · N findings
 * here", never the test-view's bare "passing ✓"). It used to click through to the
 * Design Health step; that step is retired, so it is now a read-only count — the
 * findings still render on the chain itself. The trailing "here" (fix round 1, FINDING 2) flags
 * this count as STEP-scoped, distinct from the Architecture picker's
 * view-scoped viewVerdict roll-up beside it — otherwise the same reader could
 * see "2 findings here" beside "5 CC findings" for the same view and read it
 * as a contradiction rather than two different scopes. It only ever appears
 * when `statusBySeq` is loaded (no findings context → no chip, same as
 * before). A dynamic view that resolves to
 * NO participants/persons — nothing to draw at all — now distinguishes a real,
 * known use-case view that simply hasn't been realized yet (`pendingRealization`)
 * from a synthetic/unresolvable one: the former reads "Not yet realized — part
 * of the pending realization amendment" in the pending tone, the latter keeps
 * the original generic placeholder.
 *
 * PEOPLE: a realized chain's endpoints include the use case's actors, which are not
 * System components. They are laid out in their own `person` row above the Clients
 * (flowLayout's FlowLayer) and drawn with PersonNode; calls touching them are drawn
 * like any other. An endpoint that resolves to NEITHER a component nor an actor is
 * surfaced as an "unresolved" warning chip above the canvas rather than silently
 * dropping the call's line.
 */
import { useMemo, useRef, useState, type ReactNode } from 'react';
import type { Edge, Node } from '@xyflow/react';
import Box from '@mui/material/Box';
import Chip from '@mui/material/Chip';
import IconButton from '@mui/material/IconButton';
import Tooltip from '@mui/material/Tooltip';
import Typography from '@mui/material/Typography';
import Button from '@mui/material/Button';
import ChevronLeftIcon from '@mui/icons-material/ChevronLeft';
import ChevronRightIcon from '@mui/icons-material/ChevronRight';
import ChatBubbleOutlineIcon from '@mui/icons-material/ChatBubbleOutline';
import type { DynamicViewModel, SequencedCall } from '../../contracts/adapters';
import type { ActivityNodeKind, ExpectView } from '../../contracts/types';
import { assertNever } from '../../contracts/exhaustive.ts';
import { UI_IDENTIFIERS } from '../../utilities/constants/UIIdentifiers';
import { useTokens } from '../../utilities/theme/ThemeContext';
import type { Tokens } from '../../utilities/theme/themes';
import {
  type Layer,
  type LayoutComponent,
  LAYER_ORDER,
  TRAIL_OPACITY,
  layerColors,
  computeLayout,
  decorativeNodes,
  c4Node,
  personNode,
  flowEdge,
  sortByLayoutPosition,
} from './flowLayout';
import { LayerLegend, FlowCanvas, FlowEmpty, FocusNodes, KeyGroup } from './flowShared';
import {
  ccChecksChipLabel,
  ccChecksChipShown,
  fragmentCallLessCaption,
  fragmentPositionLabel,
  fragmentRowLabel,
} from './fragmentCaption';
import { parallelIndex } from './parallelEdges';
import { seqChipLabel } from './seqChipLabel';
import { splitCallLabel } from './callLabel';

/** Per-call status for the test views: 'red' = target/failing, 'green' = passing,
 *  'planned' = a target nothing has run against yet — the same "target" tag in
 *  NEUTRAL ink (a scenario never run; designer final items: never-run is not failing). */
export type StepStatus = 'red' | 'green' | 'planned';

function statusColor(status: StepStatus | undefined, t: Tokens): string | undefined {
  if (status === undefined) return undefined;
  if (status === 'planned') return t.muted;
  // committedText (the text-safe olive): this colour also paints the status chip's
  // label, where retro's committedDot falls below AA.
  return status === 'green' ? t.committedText : t.dangerFg;
}

/** The React-Flow id for one sequenced call: stable across renders (a seq is
 *  unique within a linearization) and the key the parallel-strand slots use. */
function edgeId(r: SequencedCall): string {
  return `${String(r.seq)}-${r.from}-${r.to}`;
}

/** No trail at all — the shared empty set, so a chain rendered outside fragment
 *  mode never rebuilds its memo on a fresh identity. */
const NO_VISITED: ReadonlySet<number> = new Set<number>();

/**
 * How many already-walked calls stay DRAWN behind the current fragment.
 *
 * The bound is the whole point. An unbounded trail re-creates the very bundle
 * the filtering was introduced to remove: by step 12 a dozen walked wires are
 * back in the same horizontal corridor, and because opacity composites they read
 * as one solid band rather than twelve quiet lines. Four is enough to answer
 * "where did I just come from?" — the full chain in order is the caption rail's
 * job, and the walked NODES (unfiltered, in full colour) still carry the
 * whole route's shape.
 */
const TRAIL_LIMIT = 4;

function build(
  dv: DynamicViewModel,
  t: Tokens,
  focused: readonly SequencedCall[],
  focalComponentId: string | undefined,
  statusBySeq: Map<number, StepStatus> | undefined,
  /** Change 3 (founder QA round 3 addendum): a decision/switch call-less step
   *  highlights its DECIDER — one participant id (an actor or a component) —
   *  instead of leaving the current tier empty. Folded into `focusEndpoints`
   *  below so it gets the exact same glow a real call's endpoint gets, sitting
   *  ON TOP of the visited trail rather than replacing it. */
  focusNodeId: string | undefined,
  /** True when the walkthrough drives this chain. Fragment mode carries the
   *  three-tier treatment (current / visited / never-walked) and drops the
   *  Utilities carve-out; the self-paced step-through keeps its own, older
   *  two-tier treatment untouched. */
  fragmentMode: boolean,
  /** Founder QA round 4: the seqs of every call the reader has ALREADY walked
   *  past (callTrail.visitedSeqsForPath). Fragment mode only — this is the
   *  accreting trail that makes the chain build as you walk instead of
   *  re-rendering one lonely fragment at every step. */
  visitedSeqs: ReadonlySet<number>
): {
  nodes: Node[];
  edges: Edge[];
  colors: Record<Layer, string>;
  usedLayers: Layer[];
  /** Every id that got a node — the endpoints an edge may safely reference. */
  placed: Set<string>;
} {
  const colors = layerColors(t);
  // People occupy their own row above the Clients; the barycenter sweep then pulls
  // each Client under whoever drives it (flowLayout places row 0 in declared order).
  const placedComponents: LayoutComponent[] = [
    ...dv.persons.map((p) => ({ id: p.id, layer: 'person' as const })),
    ...dv.participants,
  ];
  const layout = computeLayout(placedComponents, dv.edges);
  const layerOf = new Map(dv.participants.map((c) => [c.id, c.layer]));
  // What is lit. THREE tiers in fragment mode (founder QA round 4): the
  // participants the current step's calls touch glow, those already WALKED keep
  // their full colour so the chain accretes behind the reader, and the
  // never-walked remainder recedes to grayscale + muted text (MUTED_NODE_STYLE —
  // not an opacity ghost, which took their labels below AA). This node treatment is
  // untouched by the edge-density fix, and deliberately so: the boxes are what
  // keep the system's shape legible once the not-yet-walked WIRES stop being
  // drawn. The self-paced step-through keeps its original two node tiers: the
  // current call's endpoints lit, the rest muted exactly as the static graph
  // mutes a hovered component's non-neighbours.
  const focusSeqs = new Set(focused.map((c) => c.seq));
  // The brighter tier always wins: a path that loops back onto its own node puts
  // that node's calls in BOTH sets, and they belong to the current fragment.
  const visited = new Set([...visitedSeqs].filter((s) => !focusSeqs.has(s)));
  // The drawn TRAIL: the most recently walked calls only (highest seqs first).
  // The NODES still tier off the full `visited` set — a walked participant stays
  // lit however long ago it was called — because boxes don't overlap and wires
  // do (see TRAIL_LIMIT).
  const trail = new Set([...visited].sort((a, b) => b - a).slice(0, TRAIL_LIMIT));
  const focusEndpoints = new Set([
    ...focused.flatMap((c) => [c.from, c.to]),
    // Change 3: the decider highlight rides the SAME endpoint set a real call's
    // endpoints use — same glow, same dimming of everyone else. With a trail
    // beneath it, the decider now lights ON TOP of the walked chain rather than
    // being the only thing on an otherwise blank canvas.
    ...(focusNodeId !== undefined ? [focusNodeId] : []),
  ]);
  const visitedEndpoints = new Set(
    dv.edges
      .filter((r) => visited.has(r.seq))
      .flatMap((r) => [r.from, r.to])
      .filter((id) => !focusEndpoints.has(id))
  );
  const hasFocus = focusEndpoints.size > 0;
  // Feeds the node tiers + the edges. Fragment mode ALWAYS mutes: a call-less
  // step with no trail behind it darkens the whole diagram (the honest picture —
  // no call has happened yet), and a step with a trail darkens everything the
  // reader has not walked.
  const muted = fragmentMode || hasFocus;
  /** Which of the three tiers a participant sits in. */
  const tierOf = (id: string): 'focus' | 'visited' | 'rest' =>
    focusEndpoints.has(id) ? 'focus' : visitedEndpoints.has(id) ? 'visited' : 'rest';

  // People first (top row), then the components in the layout's visual reading
  // order (row top→down, then x) so DOM/tab order matches what the eye sees.
  const nodes: Node[] = dv.persons.map((p) => {
    const tier = tierOf(p.id);
    const base = personNode(p, layout.pos.get(p.id) ?? { x: 0, y: 0 }, colors.person, {
      dimmed: muted && tier === 'rest',
    });
    if (tier === 'focus') return { ...base, style: { filter: `drop-shadow(0 0 6px ${t.accent})` } };
    return base;
  });

  nodes.push(
    ...sortByLayoutPosition(dv.participants, layout).map((c) => {
      const isFocal = focalComponentId !== undefined && c.id === focalComponentId;
      const tier = tierOf(c.id);
      // Dynamic lens: names + layer tags only. The current call's detail lives in the
      // step caption rail, so the node bodies stay compact (no volatility prose) — this
      // keeps heights stable and stops tall cards overlapping their neighbours.
      //
      // THE UTILITIES CARVE-OUT (never dimmed, because the static graph draws it no
      // lines) survives ONLY in the self-paced step-through it was written for. In a
      // walkthrough-driven TRACE a call to a Utility is content like any other call
      // (change 2 draws its edge), so a permanently-lit DesignHealth was simply a lie
      // about which steps touch it — the founder read it as "every step calls
      // Design Health" (QA round 4).
      const carveOut = !fragmentMode && c.layer === 'utility';
      const base = c4Node(c, layout.pos.get(c.id) ?? { x: 0, y: 0 }, colors, {
        showEncapsulates: false,
        dimmed: muted && tier === 'rest' && !isFocal && !carveOut,
      });
      if (tier === 'focus' || isFocal) {
        return {
          ...base,
          data: { ...base.data, ...(isFocal ? { color: t.accent } : {}) },
          style: { filter: `drop-shadow(0 0 6px ${t.accent})` },
        };
      }
      return base;
    })
  );
  nodes.push(...decorativeNodes(layout));

  const placed = new Set(nodes.map((n) => n.id));

  // EVERY call the reader has reached gets a line, Utilities included (change 2,
  // founder QA round 4). The static graph's no-lines-to-the-Utilities-bar
  // convention belongs to the static graph: in a CALL CHAIN the call is the
  // content, so ci-check's SystemDesignManager→DesignHealth call must be a real,
  // numbered, tintable edge — routed through the side handles into the bar
  // rather than dropped.
  //
  // No call TEXT on any line; the current fragment's lines carry only their
  // sequence chip (change 4a), which is what ties them to the caption's numbered
  // list. A call with an UNRESOLVED endpoint gets no line (there is no node to
  // attach it to) — the unresolved ids are surfaced as chips above the canvas.
  //
  // THREE EDGE TIERS, and THE TIER OWNS OPACITY in both modes:
  //
  //   active — the calls the CURRENT step realizes (the whole fragment, or the
  //            one call the self-paced step-through stands on). Full strength,
  //            ink (or the status tint), the seq chip, z above everything.
  //   trail  — the last TRAIL_LIMIT calls WALKED: a quiet muted hairline. No
  //            chip (the chip is what ties a wire to the caption's numbered
  //            list, so numbering anything but the current calls defeats it) and
  //            no status tint (a saturated stroke on a walked-past call reads as
  //            "this is the one you are looking at").
  //   rest   — hidden outright. Fading it is what produced the unreadable band:
  //            opacity composites, so a dozen ghosts sharing one corridor are
  //            not a dozen faint lines, they are one dark one.
  //
  // A status map may therefore colour the ACTIVE call's stroke and nothing else.
  // It used to lift every non-current call to 0.4 with a saturated red/green
  // stroke the moment findings loaded — overriding the muted variant entirely,
  // and on its own enough to bundle the whole chain into a band.
  const drawn = dv.edges.filter((r) => placed.has(r.from) && placed.has(r.to));
  const slots = parallelIndex(drawn.map((r) => ({ id: edgeId(r), from: r.from, to: r.to })));
  const edges: Edge[] = drawn.map((r) => {
    const slot = slots.get(edgeId(r));
    const shared = {
      dashed: r.mode !== 'sync', // queued / pub-sub calls render dashed
      toUtility: layerOf.get(r.to) === 'utility',
      ...(slot !== undefined ? { parallel: slot } : {}),
    };
    if (focusSeqs.has(r.seq)) {
      const status = statusColor(statusBySeq?.get(r.seq), t);
      return flowEdge(edgeId(r), r.from, r.to, r.label, t, {
        ...shared,
        variant: 'focus',
        opacity: 1,
        ...(status !== undefined ? { stroke: status } : {}),
        seqChip: seqChipLabel(fragmentMode, r),
      });
    }
    if (trail.has(r.seq))
      // `normal` supplies the muted stroke; only the width and tint are ours.
      return flowEdge(edgeId(r), r.from, r.to, r.label, t, {
        ...shared,
        variant: 'normal',
        opacity: TRAIL_OPACITY,
        strokeWidth: 1,
      });
    return flowEdge(edgeId(r), r.from, r.to, r.label, t, {
      ...shared,
      variant: 'muted',
      hidden: true,
    });
  });

  const present = new Set(dv.participants.map((c) => c.layer));
  const usedLayers = LAYER_ORDER.filter((l) => present.has(l));
  return { nodes, edges, colors, usedLayers, placed };
}

/** One step's expectation as a caption field, a closed switch over the Expect kinds. */
function ExpectDetail({ e, t }: { e: ExpectView; t: Tokens }): ReactNode {
  switch (e.kind) {
    case 'returns':
      return (
        <DetailField c={t.committedText} label="Returns" t={t}>
          {e.value}
        </DetailField>
      );
    case 'fails':
      return (
        <DetailField c={t.dangerFg} label="Expected to fail with" t={t}>
          {e.code.length > 0 ? e.code : 'an error (no specific code)'}
        </DetailField>
      );
    case 'succeeds':
      return (
        <DetailField label="Expected to" t={t}>
          succeed
        </DetailField>
      );
    default:
      return assertNever(e);
  }
}

/** The controls + caption for the current call in the sequence. */
/** Per-step concrete detail for the caption (test views): inputs → expected. */
export interface StepDetail {
  inputs: { name: string; value: string }[];
  /** The step's expectation (a returns value already summarised); absent when the step is unbound. */
  expect?: ExpectView;
  assertion?: string;
}

function StepBar({
  dv,
  stepIndex,
  setStepIndex,
  statusBySeq,
  detailBySeq,
  onCommentStep,
  t,
}: {
  dv: DynamicViewModel;
  stepIndex: number;
  setStepIndex: (i: number) => void;
  statusBySeq: Map<number, StepStatus> | undefined;
  detailBySeq: Map<number, StepDetail> | undefined;
  /** When provided, the caption bar shows a Comment button that anchors this step. */
  onCommentStep: ((edge: SequencedCall) => void) | undefined;
  t: Tokens;
}): ReactNode {
  const total = dv.edges.length;
  const current = dv.edges[stepIndex];
  // Endpoint display names: components by name, people by their (id) name.
  const nameOf = useMemo(
    () =>
      new Map([
        ...dv.persons.map((p): [string, string] => [p.id, p.id]),
        ...dv.participants.map((c): [string, string] => [c.id, c.name]),
      ]),
    [dv.participants, dv.persons]
  );
  // Focus target after every step change (mirrors UseCaseWalkthrough's treatment):
  // the Prev/Next button just clicked can DISABLE on reaching a boundary (step 1 /
  // step N), which would silently drop keyboard focus to <body>. The step caption's
  // first line is the stable landing spot, and its role="status" live region
  // announces the new step — activity step AND call — to AT.
  const captionRef = useRef<HTMLElement>(null);
  if (total === 0 || current === undefined) return null;

  const btnSx = {
    color: t.ink,
    border: `1.5px solid ${t.line}`,
    borderRadius: 1,
    p: 0.5,
    '&.Mui-disabled': { color: t.muted, opacity: 0.4 },
  };
  const status = statusBySeq?.get(current.seq);
  const captionAccent = statusColor(status, t) ?? t.accentInk;
  const detail = detailBySeq?.get(current.seq);
  // Two-level caption. Level 1 = WHERE in the use case you are (the activity step
  // this call was authored on, and which of that step's calls this is); level 2 =
  // the call itself. A blank step label (a view with no linked activity diagram)
  // degrades to the plain counter rather than a dangling dash.
  const stepCaption =
    `Step ${String(current.seq)} of ${String(total)}` +
    (current.stepLabel.length > 0 ? ` — ${current.stepLabel}` : '') +
    ` (call ${String(current.callInStep)}/${String(current.callsInStep)})`;

  return (
    <Box sx={{ mb: 1.5 }}>
      <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, mb: 1 }}>
        <IconButton
          aria-label="Previous step"
          data-testid={UI_IDENTIFIERS.Architecture.DYNAMIC_STEP_PREV}
          disabled={stepIndex <= 0}
          size="small"
          sx={btnSx}
          onClick={() => {
            setStepIndex(stepIndex - 1);
            captionRef.current?.focus();
          }}
        >
          <ChevronLeftIcon fontSize="small" />
        </IconButton>
        {/* Visual pagination between the arrows. The spoken counter (and the focus
            landing spot) is the caption's first line below, which carries the same
            position PLUS the activity step it belongs to — so it is aria-hidden
            here to avoid announcing the position twice. */}
        <Typography
          aria-hidden="true"
          sx={{
            fontFamily: t.mono,
            fontSize: 12,
            color: t.muted,
            minWidth: 60,
            textAlign: 'center',
          }}
        >
          {stepIndex + 1} / {total}
        </Typography>
        <IconButton
          aria-label="Next step"
          data-testid={UI_IDENTIFIERS.Architecture.DYNAMIC_STEP_NEXT}
          disabled={stepIndex >= total - 1}
          size="small"
          sx={btnSx}
          onClick={() => {
            setStepIndex(stepIndex + 1);
            captionRef.current?.focus();
          }}
        >
          <ChevronRightIcon fontSize="small" />
        </IconButton>
        {status !== undefined ? (
          // The tag is jargon on its own ("target" of what?), so it says what it
          // means on hover AND on keyboard focus (tabIndex 0 → the Tooltip opens).
          <Tooltip
            describeChild
            title={
              status === 'green'
                ? 'A call into the component under test — passing in the latest run'
                : 'A call into the component under test'
            }
          >
            <Chip
              data-step-status={status}
              label={status === 'green' ? 'passing ✓' : 'target'}
              size="small"
              sx={{
                height: 18,
                fontFamily: t.mono,
                fontSize: 9,
                fontWeight: 700,
                bgcolor: 'transparent',
                color: captionAccent,
                border: `1.5px solid ${captionAccent}`,
              }}
              tabIndex={0}
            />
          </Tooltip>
        ) : null}
        {onCommentStep !== undefined ? (
          <>
            <Box sx={{ flexGrow: 1 }} />
            <Button
              data-testid={UI_IDENTIFIERS.Comments.STEP_COMMENT}
              size="small"
              startIcon={<ChatBubbleOutlineIcon sx={{ fontSize: 14 }} />}
              sx={{
                py: 0.25,
                color: t.accentText,
                bgcolor: t.accent,
                border: `1.5px solid ${t.line}`,
                fontFamily: t.mono,
                '&:hover': { bgcolor: t.accent2 },
              }}
              onClick={() => {
                onCommentStep(current);
              }}
            >
              Comment
            </Button>
          </>
        ) : null}
      </Box>
      <Box
        sx={{
          p: 1.25,
          border: `1.5px solid ${t.line}`,
          borderLeft: `3px solid ${captionAccent}`,
          borderRadius: 1,
          bgcolor: t.paper,
        }}
      >
        {/* Level 1 — the activity step. Also the live region + focus landing spot. */}
        <Typography
          aria-live="polite"
          ref={captionRef}
          role="status"
          sx={{
            fontFamily: t.mono,
            fontWeight: 700,
            fontSize: 13,
            color: t.ink,
            wordBreak: 'break-word',
            outline: 'none',
            '&:focus-visible': { outline: `2px solid ${t.accent}`, outlineOffset: 2 },
          }}
          tabIndex={-1}
        >
          {stepCaption}
        </Typography>
        {/* Level 2 — the call this step makes, and between whom. */}
        <CallLine
          from={nameOf.get(current.from) ?? current.from}
          label={current.label}
          t={t}
          to={nameOf.get(current.to) ?? current.to}
        />
        {detail !== undefined ? (
          <Box
            component="dl"
            sx={{
              mt: 1,
              mb: 0,
              display: 'grid',
              gridTemplateColumns: 'max-content 1fr',
              columnGap: 1.5,
              rowGap: 0.5,
              alignItems: 'baseline',
            }}
          >
            {detail.inputs.length > 0 ? (
              <DetailField label="Inputs" t={t}>
                <Box
                  component="ul"
                  sx={{
                    m: 0,
                    p: 0,
                    listStyle: 'none',
                    display: 'flex',
                    flexWrap: 'wrap',
                    gap: 0.75,
                  }}
                >
                  {detail.inputs.map((a) => (
                    <Box
                      component="li"
                      key={a.name}
                      sx={{
                        px: 0.75,
                        py: 0.15,
                        border: `1px solid ${t.line}`,
                        borderRadius: 1,
                        bgcolor: t.paperAlt,
                      }}
                    >
                      <Box component="span" sx={{ fontWeight: 700 }}>
                        {a.name}
                      </Box>
                      {': '}
                      {a.value}
                    </Box>
                  ))}
                </Box>
              </DetailField>
            ) : null}
            {detail.expect !== undefined ? <ExpectDetail e={detail.expect} t={t} /> : null}
            {detail.assertion !== undefined && detail.assertion.length > 0 ? (
              <DetailField label="Checks that" t={t}>
                {detail.assertion}
              </DetailField>
            ) : null}
          </Box>
        ) : null}
      </Box>
    </Box>
  );
}

/**
 * The caption for the FRAGMENT the walkthrough is standing on: every call the
 * current activity step realizes, listed together, in the same card the
 * step-through's caption uses. There is deliberately no Prev/Next here — the
 * walkthrough beside it owns the navigation (founder QA round 2), so this rail
 * reports rather than steers.
 */
function FragmentBar({
  dv,
  calls,
  hasTrail,
  focusStepNodeId,
  focusStepKind,
  focusDecider,
  statusBySeq,
  ccFindingsCount,
  onCommentStep,
  t,
}: {
  dv: DynamicViewModel;
  /** Founder QA round 4: the reader has already walked past at least one call,
   *  so the canvas is showing a lit trail even when this step realizes nothing.
   *  Drives the call-less copy — "nothing here" vs "nothing NEW here". */
  hasTrail: boolean;
  /** The focused step's calls in chain order — EMPTY when the step realizes
   *  none (an unrealized node the reader walked onto, or the entry chooser). */
  calls: readonly SequencedCall[];
  /** The activity node id the walkthrough is standing on ('' = the multi-root
   *  entry chooser) — needed only to pick the right call-less heading. */
  focusStepNodeId: string;
  /** That node's ActivityNodeKind, when the caller (ArchitectureView) knows
   *  it — differentiates a real realization gap from a by-design
   *  control-flow step when `calls` is empty (founder QA round 3). */
  focusStepKind: ActivityNodeKind | undefined;
  /** Change 3 (founder QA round 3 addendum): a decision/switch call-less step's
   *  resolved decider (an actor or the entry Manager) — the highest-precedence
   *  call-less caption (`fragmentCallLessCaption`) when `calls` is empty.
   *  Undefined for every other call-less kind, or when no decider resolved. */
  focusDecider: { id: string; label: string } | undefined;
  statusBySeq: Map<number, StepStatus> | undefined;
  /** Task 6 (call-chain rollout): the count of CC findings anchored to THIS
   *  fragment's step (ArchitectureView's `stepFindings(focusStepNodeId).length`
   *  — the exact same join `statusBySeq` used to decide red/green for this
   *  step, so the chip's count can never disagree with its own tint). Only
   *  ever read when `worst === 'red'`; a clean fragment never consults it. */
  ccFindingsCount: number | undefined;
  /** When provided, a Comment button anchoring the fragment's FIRST call. */
  onCommentStep: ((edge: SequencedCall) => void) | undefined;
  t: Tokens;
}): ReactNode {
  // Endpoint display names: components by name, people by their (id) name.
  const nameOf = useMemo(
    () =>
      new Map([
        ...dv.persons.map((p): [string, string] => [p.id, p.id]),
        ...dv.participants.map((c): [string, string] => [c.id, c.name]),
      ]),
    [dv.participants, dv.persons]
  );
  const first = calls[0];
  // Loudest status across the fragment: one flagged call tints the whole card,
  // the same way a single failing call tints its step in the step-through.
  const statuses = calls.map((c) => statusBySeq?.get(c.seq));
  const worst: StepStatus | undefined = statuses.includes('red')
    ? 'red'
    : statuses.includes('green')
      ? 'green'
      : statuses.includes('planned')
        ? 'planned'
        : undefined;
  const captionAccent = statusColor(worst, t) ?? t.accentInk;
  const stepLabel = first !== undefined && first.stepLabel.length > 0 ? first.stepLabel : undefined;
  // Where this fragment sits in the WHOLE chain (founder QA round 4): a step's
  // own "3 calls" says nothing about progress through 22.
  const position = fragmentPositionLabel(
    calls.map((c) => c.seq),
    dv.edges.length
  );
  // A call-less fragment's two lines are decided TOGETHER (fix round 1) so the
  // heading and its gloss can never disagree — in particular so a realization
  // gap is never softened by the trail's reassuring second line.
  const callLess =
    first === undefined
      ? fragmentCallLessCaption(focusStepNodeId, focusStepKind, hasTrail, focusDecider?.label)
      : undefined;
  const heading =
    first !== undefined
      ? `Step: ${stepLabel ?? first.stepNodeId} — ${String(calls.length)} call${
          calls.length === 1 ? '' : 's'
        }${position !== undefined ? ` · ${position}` : ''}`
      : (callLess?.heading ?? '');

  return (
    <Box sx={{ mb: 1.5 }}>
      <Box
        data-testid={UI_IDENTIFIERS.Architecture.DYNAMIC_FRAGMENT}
        sx={{
          p: 1.25,
          border: `1.5px solid ${t.line}`,
          borderLeft: `3px solid ${captionAccent}`,
          borderRadius: 1,
          bgcolor: t.paper,
        }}
      >
        <Box sx={{ display: 'flex', alignItems: 'center', gap: 1, flexWrap: 'wrap' }}>
          {/* The live region: the walkthrough moved the focus, so this rail is
              what announces WHERE the chain now stands. */}
          <Typography
            aria-live="polite"
            role="status"
            sx={{
              fontFamily: t.mono,
              fontWeight: 700,
              fontSize: 13,
              color: t.ink,
              wordBreak: 'break-word',
            }}
          >
            {heading}
          </Typography>
          {/* The call-chain CHECKS chip speaks only to a verdict (red/green); a
              'planned' target (a never-run test view) has none to report. */}
          {ccChecksChipShown(worst) ? (
            <Box
              component="span"
              data-testid={UI_IDENTIFIERS.Architecture.CC_CHECKS_CHIP}
              sx={{
                minHeight: 18,
                py: 0.25,
                whiteSpace: 'nowrap',
                flexShrink: 0,
                display: 'inline-flex',
                alignItems: 'center',
                fontFamily: t.mono,
                fontSize: 9,
                fontWeight: 700,
                color: captionAccent,
                border: `1.5px solid ${captionAccent}`,
                borderRadius: 1,
                px: 0.75,
              }}
            >
              {ccChecksChipLabel(worst, ccFindingsCount ?? 0)}
            </Box>
          ) : null}
          {onCommentStep !== undefined && first !== undefined ? (
            <>
              <Box sx={{ flexGrow: 1 }} />
              <Button
                data-testid={UI_IDENTIFIERS.Comments.STEP_COMMENT}
                size="small"
                startIcon={<ChatBubbleOutlineIcon sx={{ fontSize: 14 }} />}
                sx={{
                  py: 0.25,
                  color: t.accentText,
                  bgcolor: t.accent,
                  border: `1.5px solid ${t.line}`,
                  fontFamily: t.mono,
                  '&:hover': { bgcolor: t.accent2 },
                }}
                onClick={() => {
                  onCommentStep(first);
                }}
              >
                Comment
              </Button>
            </>
          ) : null}
        </Box>
        {calls.length > 0 ? (
          <Box
            component="ol"
            sx={{
              mt: 0.5,
              mb: 0,
              p: 0,
              listStyle: 'none',
              display: 'flex',
              flexDirection: 'column',
              gap: 0.75,
            }}
          >
            {calls.map((c) => (
              <Box component="li" key={c.seq}>
                <CallLine
                  from={nameOf.get(c.from) ?? c.from}
                  label={c.label}
                  prefix={`${fragmentRowLabel(c)}.`}
                  t={t}
                  to={nameOf.get(c.to) ?? c.to}
                />
              </Box>
            ))}
          </Box>
        ) : callLess?.body !== undefined ? (
          <Typography sx={{ fontFamily: t.body, fontSize: 11.5, color: t.muted, mt: 0.5 }}>
            {callLess.body}
          </Typography>
        ) : null}
      </Box>
    </Box>
  );
}

/**
 * One call in a step caption, read as a sentence rather than a signature: the
 * operation name (a short identifier) and who calls whom on the first line, what
 * it does as prose beneath, and its arguments as a quiet "passes …" line. The
 * authored label is split by `splitCallLabel`; a label that is not call-shaped
 * renders whole, as prose.
 */
function CallLine({
  label,
  from,
  to,
  prefix,
  t,
}: {
  label: string;
  from: string;
  to: string;
  /** The step-relative number ("1a.") a fragment row leads with. */
  prefix?: string;
  t: Tokens;
}): ReactNode {
  const { op, args, gloss } = splitCallLabel(label);
  return (
    <Box sx={{ mt: 0.25 }}>
      <Typography sx={{ fontFamily: t.body, fontSize: 13, color: t.ink, wordBreak: 'break-word' }}>
        {prefix !== undefined ? (
          <Box component="span" sx={{ fontFamily: t.mono, fontSize: 12, color: t.muted, mr: 0.75 }}>
            {prefix}
          </Box>
        ) : null}
        {op.length > 0 ? (
          <Box component="span" sx={{ fontFamily: t.mono, fontSize: 12.5, fontWeight: 700 }}>
            {op}
          </Box>
        ) : null}
        <Box component="span" sx={{ color: t.muted }}>
          {op.length > 0 ? ' · ' : ''}
          {from} → {to}
        </Box>
      </Typography>
      {gloss.length > 0 ? (
        <Typography
          sx={{
            fontFamily: t.body,
            fontSize: 12.5,
            color: t.ink,
            lineHeight: 1.45,
            wordBreak: 'break-word',
          }}
        >
          {gloss}
        </Typography>
      ) : null}
      {args.length > 0 ? (
        <Typography
          sx={{ fontFamily: t.body, fontSize: 12, color: t.muted, wordBreak: 'break-word' }}
        >
          Passes {args}
        </Typography>
      ) : null}
    </Box>
  );
}

/**
 * One labelled field of a test step's concrete detail — a definition-list pair
 * (label → value) in reading type, never a code row: the values are test data a
 * reviewer reads as prose, so they render as text, not as a monospace listing.
 */
function DetailField({
  label,
  c,
  t,
  children,
}: {
  label: string;
  c?: string;
  t: Tokens;
  children: ReactNode;
}): ReactNode {
  return (
    <>
      <Typography
        component="dt"
        sx={{ fontFamily: t.body, fontSize: 12, fontWeight: 700, color: c ?? t.muted }}
      >
        {label}
      </Typography>
      <Typography
        component="dd"
        sx={{
          m: 0,
          fontFamily: t.body,
          fontSize: 12.5,
          color: c ?? t.ink,
          wordBreak: 'break-word',
        }}
      >
        {children}
      </Typography>
    </>
  );
}

/** The step the walk starts (and restarts) on: `initialStep` clamped into the
 *  view's range. Non-finite input degrades to the first step. */
function clampStep(initialStep: number | undefined, count: number): number {
  const last = Math.max(count - 1, 0);
  if (initialStep === undefined || !Number.isFinite(initialStep)) return 0;
  return Math.min(Math.max(Math.trunc(initialStep), 0), last);
}

export function DynamicViewFlow({
  dv,
  resetKey,
  height = 600,
  focalComponentId,
  initialStep,
  statusBySeq,
  detailBySeq,
  focusStepNodeId,
  focusStepKind,
  focusDecider,
  visitedSeqs,
  onCommentStep,
  ccFindingsCount,
  pendingRealization = false,
}: {
  /** The ordered call chain to render (system use case or test scenario). */
  dv: DynamicViewModel;
  /** Changing this restarts the step-through at `initialStep` (e.g. the picked
   *  view/scenario id). */
  resetKey: string;
  /** A fixed pixel height (the historical default) or a CSS length — the
   *  Architecture lens' walkthrough-driven trace passes a viewport-relative
   *  `clamp(...)` so the chain fits above the fold beside the walkthrough
   *  (founder QA round 5). */
  height?: number | string;
  /** Optional component id (kebab-case) to visually emphasize in the diagram. */
  focalComponentId?: string;
  /** Optional 0-based step to open on, clamped into range — the landing step of a
   *  deep link into one call of the chain. Re-applied whenever `resetKey` changes;
   *  the reader owns the position afterwards. Default: the first step. */
  initialStep?: number;
  /** Optional per-call status colouring: seq → 'red' | 'green' (test-view run
   *  status, or the owning step's CC findings — see callStatus.ts). */
  statusBySeq?: Map<number, StepStatus>;
  /** Optional per-call concrete detail (test views): seq → inputs / expected. */
  detailBySeq?: Map<number, StepDetail>;
  /** FRAGMENT MODE (founder QA round 2): follow a use-case walkthrough instead of
   *  paging calls yourself. Defined = the activity node the reader is standing
   *  on; ALL of that step's calls light up together and the internal step-through
   *  (Prev/Next + its single-call caption) gives way to a fragment caption
   *  listing them. An id no call was authored on — including '' (the multi-root
   *  entry chooser, or a step the chain does not realize) — renders the chain
   *  with nothing focused and says so. Undefined = the self-driven step-through. */
  focusStepNodeId?: string;
  /** The focused node's ActivityNodeKind, when the caller (ArchitectureView)
   *  knows it — used only to pick the right call-less caption (a real
   *  realization gap vs. a by-design control-flow step; founder QA round 3).
   *  Ignored outside fragment mode. */
  focusStepKind?: ActivityNodeKind;
  /** Change 3 (founder QA round 3 addendum): the resolved DECIDER for a
   *  decision/switch call-less step — one participant (an actor or the use
   *  case's entry Manager) to highlight instead of muting everything, per
   *  ArchitectureView's `resolveDecider`. Ignored when `calls` is non-empty
   *  or outside fragment mode; undefined falls back to `muteAll`. */
  focusDecider?: { id: string; label: string };
  /** FRAGMENT MODE, founder QA round 4 (the visited trail): the seqs of every
   *  call the reader has already walked past — the caller derives them from the
   *  walkthrough's breadcrumb path (callTrail.visitedSeqsForPath), so Back and
   *  Restart shrink the trail with no extra state anywhere. Those calls hold a
   *  mid tint between the current fragment and the never-walked remainder, which
   *  is what makes the chain BUILD as you walk instead of re-lighting one lonely
   *  fragment per step. Must be a stable identity across renders (a useMemo) —
   *  it feeds the layout memo. Omitted / empty = nothing walked yet. */
  visitedSeqs?: ReadonlySet<number>;
  /** Optional per-step comment handler: enables a Comment button in the caption bar
   *  that arms an anchor for the current call — the fragment's FIRST call in
   *  fragment mode (system-design use only; omitted for the read-only
   *  test-scenario views). */
  onCommentStep?: ((edge: SequencedCall) => void) | undefined;
  /** Task 6 (call-chain rollout): the CC finding count for the CURRENT fragment
   *  step, fed straight to FragmentBar's CC-checks chip (see its own doc). Fed
   *  by ArchitectureView from the same `stepFindings` join `statusBySeq` used to
   *  decide this step's tint — never independently sourced, so the chip's
   *  count and its color can never disagree. Ignored outside fragment mode. */
  ccFindingsCount?: number;
  /** Task 6 (call-chain rollout): true when THIS is a real, known dynamic view
   *  (present in the Architecture picker) that simply authors no calls yet —
   *  distinct from a synthetic/unresolvable view (an unknown key, or no system
   *  model at all). Only consulted on the empty-chain guard below, to pick the
   *  honest "pending realization amendment" copy over the generic fallback.
   *  Default false keeps every other caller (ServiceContractView,
   *  ScenarioBrowser, and the no-model case) on the original generic message. */
  pendingRealization?: boolean;
}): ReactNode {
  const t = useTokens();
  const [stepIndex, setStepIndex] = useState(() => clampStep(initialStep, dv.edges.length));
  // Restart the walk whenever the selected view changes (reset-on-prop-change
  // during render — the React-recommended alternative to a setState effect),
  // landing on the caller's requested step rather than always step 1.
  const [prevKey, setPrevKey] = useState(resetKey);
  if (prevKey !== resetKey) {
    setPrevKey(resetKey);
    setStepIndex(clampStep(initialStep, dv.edges.length));
  }
  const safeStep = Math.min(Math.max(stepIndex, 0), Math.max(dv.edges.length - 1, 0));

  // What the diagram lights. Fragment mode takes every call the driving
  // walkthrough's current step authored (both surfaces of a dual-entry step
  // light together — that is the point); otherwise it is the one call the
  // internal step-through stands on.
  const fragmentMode = focusStepNodeId !== undefined;
  const currentCall = dv.edges[safeStep];
  const focusedCalls = useMemo(
    () =>
      focusStepNodeId !== undefined
        ? dv.edges.filter((e) => e.stepNodeId === focusStepNodeId)
        : currentCall !== undefined
          ? [currentCall]
          : [],
    [dv.edges, focusStepNodeId, currentCall]
  );
  // Fragment mode's call-less steps (an unrealized node, a control-flow step by
  // design, the multi-root entry chooser) light no CURRENT fragment. They no
  // longer blank the diagram (founder QA round 4): the visited trail stays lit
  // beneath them, and only a step reached with nothing walked yet — the start
  // node, the entry chooser — darkens everything, which is then the honest
  // picture rather than a contradiction of its own caption. A resolved decider
  // (change 3 addendum) still lights on top of whatever the trail shows.
  const callLess = fragmentMode && focusedCalls.length === 0;
  const focusNodeId = callLess ? focusDecider?.id : undefined;
  // Outside fragment mode the trail is meaningless — the reader is paging calls
  // one at a time, not walking a route — so it is pinned empty there.
  const visited = fragmentMode ? (visitedSeqs ?? NO_VISITED) : NO_VISITED;
  const hasTrail = visited.size > 0;

  const { nodes, edges, colors, usedLayers, placed } = useMemo(
    () =>
      build(dv, t, focusedCalls, focalComponentId, statusBySeq, focusNodeId, fragmentMode, visited),
    [dv, t, focusedCalls, focalComponentId, statusBySeq, focusNodeId, fragmentMode, visited]
  );

  // Recenter the camera on what is lit (only the endpoints that actually got a
  // node — an unresolved id would frame nothing). Deduped: a fragment's calls
  // routinely share an endpoint. Only consumed by the self-driven step-through's
  // per-step FocusNodes below — fragment mode's camera never moves per step.
  const focusIds = useMemo(
    () => [...new Set(focusedCalls.flatMap((c) => [c.from, c.to]))].filter((id) => placed.has(id)),
    [focusedCalls, placed]
  );

  if (dv.participants.length === 0 && dv.persons.length === 0) {
    return pendingRealization ? (
      <FlowEmpty
        label="Not yet realized — part of the pending realization amendment."
        t={t}
        tone="pending"
      />
    ) : (
      <FlowEmpty label="No call chain to render yet." t={t} />
    );
  }

  return (
    <Box>
      {fragmentMode ? (
        <FragmentBar
          calls={focusedCalls}
          ccFindingsCount={ccFindingsCount}
          dv={dv}
          focusDecider={focusDecider}
          focusStepKind={focusStepKind}
          focusStepNodeId={focusStepNodeId}
          hasTrail={hasTrail}
          statusBySeq={statusBySeq}
          t={t}
          onCommentStep={onCommentStep}
        />
      ) : (
        <StepBar
          detailBySeq={detailBySeq}
          dv={dv}
          setStepIndex={setStepIndex}
          statusBySeq={statusBySeq}
          stepIndex={safeStep}
          t={t}
          onCommentStep={onCommentStep}
        />
      )}
      <UnresolvedChips ids={dv.unresolved} t={t} />
      {/* STILL CAMERA in fragment mode (founder QA round 3): keying the canvas to
          `resetKey` remounts ReactFlow whenever the VIEW changes, so its own
          `fitView` prop (FlowCanvas) fits the whole diagram once — the same
          initial-fit mechanism every flow lens uses on mount — and then nothing
          moves the camera again while the walkthrough steps (no FocusNodes here).
          The self-driven step-through keeps its own key (stable across steps) and
          its per-step FocusNodes recenter, unchanged. */}
      <LayerLegend
        colors={colors}
        edgeKinds={{
          sync: dv.edges.some((r) => r.mode === 'sync'),
          async: dv.edges.some((r) => r.mode !== 'sync'),
        }}
        footer={<DynamicKey fragmentMode={fragmentMode} t={t} />}
        t={t}
        usedLayers={usedLayers}
      />
      <FlowCanvas
        edges={edges}
        height={height}
        key={fragmentMode ? `fragment:${resetKey}` : 'step-through'}
        nodes={nodes}
        t={t}
      >
        {!fragmentMode && <FocusNodes dep={String(safeStep)} nodeIds={focusIds} />}
      </FlowCanvas>
    </Box>
  );
}

/** The Dynamic lens' own visual vocabulary, keyed beside the layers: what the
 *  glow, the numbered arrows and (walkthrough-driven only) the faint trail mean.
 *  Without it the lit / receded tiers read as decoration. */
function DynamicKey({ fragmentMode, t }: { fragmentMode: boolean; t: Tokens }): ReactNode {
  const rows = fragmentMode
    ? [
        'glowing = takes part in this step',
        'numbered = this step’s calls, in order',
        'faint = calls already walked',
        'grey = not reached yet',
      ]
    : [
        'glowing = the two sides of this call',
        'numbered = the current call',
        'grey = not in this call',
      ];
  return (
    <KeyGroup label="Highlight" t={t}>
      {rows.map((r) => (
        <Typography key={r} sx={{ fontFamily: t.mono, fontSize: 11, color: t.ink }}>
          {r}
        </Typography>
      ))}
    </KeyGroup>
  );
}

/**
 * The warning row for call endpoints that resolve to NEITHER a System component
 * nor a use-case actor (adapters' `unresolved`): a dangling id in the authored
 * call chain. Surfaced as chips above the canvas — those calls can be drawn no
 * line, and a silently missing arrow would read as a complete chain.
 */
function UnresolvedChips({ ids, t }: { ids: string[]; t: Tokens }): ReactNode {
  if (ids.length === 0) return null;
  return (
    <Box
      sx={{
        display: 'flex',
        alignItems: 'center',
        flexWrap: 'wrap',
        gap: 0.75,
        mb: 1,
        p: 0.75,
        border: `1.5px solid ${t.awaitingFg}`,
        borderRadius: 1,
        bgcolor: t.paper,
      }}
    >
      <Typography
        sx={{
          fontFamily: t.mono,
          fontSize: 9,
          fontWeight: 700,
          letterSpacing: '0.08em',
          textTransform: 'uppercase',
          color: t.awaitingFg,
        }}
      >
        Unresolved endpoints
      </Typography>
      {ids.map((id) => (
        <Chip
          key={id}
          label={id}
          size="small"
          sx={{
            height: 18,
            fontFamily: t.mono,
            fontSize: 9,
            fontWeight: 700,
            bgcolor: 'transparent',
            color: t.awaitingFg,
            border: `1.5px solid ${t.awaitingFg}`,
          }}
        />
      ))}
      <Typography sx={{ fontFamily: t.body, fontSize: 11, color: t.muted }}>
        named by a call but neither a component nor an actor — those calls are not drawn.
      </Typography>
    </Box>
  );
}
