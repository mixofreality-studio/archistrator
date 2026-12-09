/**
 * One test-plan STIMULUS as a code-level diagram — pure (no React).
 *
 * The same left-to-right language as the contract's Interface tab
 * (codeDiagram/codeDiagramModel.ts):
 *
 *   LEFT    the caller («actor» Architect User, or the calling component) and the
 *           principal it runs as, then what it passes in: plain values in one
 *           «parameters» class (a ref reads `← s1.result.listId`, the earlier
 *           result it is taken from), each structured value as its own class, and a
 *           browser step's «gesture», one numbered row per UI action
 *   MIDDLE  the target component's «interface», the invoked operation highlighted
 *   RIGHT   what must come back — the «result» (or the «error» it must fail with;
 *           a browser step states none), what the user must see (each observation
 *           marked immediate / final page), each «probe» that reads the step's
 *           effect on a dotted edge (differential marked), and the replies the path
 *           sends to an actor
 *
 * A step no plan lowers draws its values as marked "not bound yet" rows inside
 * their class, never as loose text. `stimulusDiagram` returns the boxes per side
 * plus a plain-text summary for a screen reader.
 */
import type { ArgView, ExpectView, LoweredUIView, ProbeView } from '../../../contracts/types';
import { assertNever } from '../../../contracts/exhaustive.ts';
import { readableType } from '../contractCode.ts';
import {
  isRecordValue,
  owedRow,
  rowsFromValue,
  type ClassBoxSpec,
  type ClassRow,
} from '../codeDiagram/codeDiagramModel.ts';
import { readValue, summarize, valueSummary } from '../primitives/valueTree.ts';
import {
  argValueText,
  differentialText,
  observationText,
  replyAddressee,
  type InputRow,
  type Party,
  type ReplyRow,
  type StimulusRow,
} from './scenarioPresentation';

export interface StimulusDiagram {
  left: ClassBoxSpec[];
  right: ClassBoxSpec[];
  /** The interface box: the target, the invoked operation, one line about it. */
  iface: { stereotype: string; title: string; op: string; detail: string };
  summary: string;
}

/** A party's stereotype, in words a first-time reader knows. */
function partyStereotype(p: Party): string {
  switch (p.kind) {
    case 'actor':
      return '«actor» a person using the system';
    case 'timer':
      return '«time event» a schedule fires';
    case 'unknown':
      return '«unresolved» not in the committed architecture';
    case 'component':
      return `«${p.layer ?? 'component'}»`;
  }
}

/** A ref's hover: where its value comes from. */
const REF_TIP = 'read from an earlier result when the test runs';

/** One argument as rows: a structured literal lists its fields, anything else is one row. */
function argRows(a: ArgView, prefix: string, section: string): ClassRow[] {
  switch (a.kind) {
    case 'literal':
      return isRecordValue(a.value)
        ? rowsFromValue(a.value, a.name, `${prefix}${a.name}:`).map((r) => ({
            ...r,
            section: `${section} ${a.name}`,
          }))
        : [{ key: `${prefix}${a.name}`, name: a.name, value: valueSummary(a.value), section }];
    case 'ref':
      return [
        {
          key: `${prefix}${a.name}`,
          name: a.name,
          value: argValueText(a),
          valueTip: REF_TIP,
          section,
        },
      ];
    default:
      return assertNever(a);
  }
}

function probeBox(id: string, pr: ProbeView): ClassBoxSpec {
  const asks: ClassRow[] =
    pr.inputs.length === 0
      ? [
          {
            key: 'asks:none',
            name: 'with',
            value: 'no inputs',
            tone: 'muted',
            section: 'Asks with',
          },
        ]
      : pr.inputs.flatMap((a) => argRows(a, 'asks:', 'Asks with'));
  return {
    id,
    role: 'proof',
    stereotype: `«probe» reads ${pr.component}${pr.as.length > 0 ? ` as ${pr.as}` : ''}`,
    title: pr.operation,
    rows: [
      ...asks,
      ...probeAnswers(pr.expect),
      {
        key: 'differential',
        name: pr.differential ? 'differential' : 'after only',
        value: differentialText(pr),
        tone: pr.differential ? 'normal' : 'muted',
        section: 'Read',
      },
    ],
    provesAbove: true,
  };
}

/** The rows a probe's expectation reads as, a closed switch over the Expect kinds. */
function probeAnswers(ex: ExpectView): ClassRow[] {
  switch (ex.kind) {
    case 'returns':
      return rowsFromValue(ex.value, 'answer', 'answer:').map((r) => ({
        ...r,
        section: 'Must answer',
      }));
    case 'fails':
      return [
        {
          key: 'answer:error',
          name: 'fails with',
          value: ex.code.length > 0 ? ex.code : 'any error',
          tone: 'danger',
          section: 'Must answer',
        },
      ];
    case 'succeeds':
      return [
        {
          key: 'answer:any',
          name: 'answer',
          value: 'succeeds, without an error',
          tone: 'muted',
          section: 'Must answer',
        },
      ];
    default:
      return assertNever(ex);
  }
}

/** A reply the path sends to an actor: a sequencing fact, no payload. */
function replyBox(r: ReplyRow, id: string): ClassBoxSpec {
  return {
    id,
    role: 'output',
    stereotype: '«reply» sent to an actor',
    title: r.text,
    rows: r.to.length > 0 ? [{ key: 'to', name: 'replies to', value: replyAddressee(r) }] : [],
  };
}

/** What the user must see after a browser step's gesture, each observation marked. */
function seesBox(ui: LoweredUIView): ClassBoxSpec {
  return {
    id: 'sees',
    role: 'output',
    stereotype: '«page» the user must see',
    title: 'On screen',
    rows: ui.observations.map((o, k) => ({
      key: `o-${String(k)}`,
      name: o.observable,
      value: observationText(o),
    })),
    emptyText: 'the step states nothing the user must see',
  };
}

/** A browser step's gesture: its UI actions in order. */
function gestureBox(ui: LoweredUIView): ClassBoxSpec {
  return {
    id: 'gesture',
    role: 'input',
    stereotype: `«gesture» ${String(ui.actions.length)} UI ${ui.actions.length === 1 ? 'action' : 'actions'}, in order`,
    title: 'The user',
    rows: ui.actions.map((a, k) => ({
      key: `g-${String(k)}`,
      name: `${String(k + 1)} ${a.action}`,
      value: a.value.length > 0 ? `${a.target} · “${a.value}”` : a.target,
    })),
  };
}

/** `action 1`, `action 2`… — the numbered inputs one repeated param became. */
function sequenceOf(
  inputs: readonly InputRow[],
  name: string
): { base: string; members: InputRow[] } | undefined {
  const m = /^(.*) 1$/.exec(name);
  if (m?.[1] === undefined) return undefined;
  const base = m[1];
  const members = inputs.filter(
    (x) => x.name.startsWith(`${base} `) && /^\d+$/.test(x.name.slice(base.length + 1))
  );
  return members.length > 1 ? { base, members } : undefined;
}

/**
 * One step of a sequence as a row: its number and its `kind` as the name
 * ("1 navigate"), the other fields' values as the value ("amend-rationale · Add
 * the use case…"). A step with no `kind` is its summary.
 */
function stepRow(raw: string, k: number): { name: string; value: string } {
  const tree = readValue(raw);
  if (tree.kind !== 'record') return { name: String(k + 1), value: summarize(tree) };
  const kind = tree.fields.find((f) => f.key === 'kind');
  const rest = tree.fields.filter((f) => f.key !== 'kind').map((f) => summarize(f.value));
  return {
    name: `${String(k + 1)}${kind !== undefined ? ` ${summarize(kind.value)}` : ''}`,
    value: rest.join(' · '),
  };
}

/** One member of a sequence as a row, by what it is given. */
function sequenceRow(m: InputRow, k: number): ClassRow {
  const key = `s-${String(k)}`;
  const v = m.value;
  switch (v.kind) {
    case 'literal':
      return { key, ...stepRow(v.value, k) };
    case 'ref':
      return { key, name: String(k + 1), value: argValueText(v), valueTip: REF_TIP };
    case 'omitted':
      return { key, name: String(k + 1), value: 'omitted', tone: 'muted' };
    case 'unbound':
      return owedRow(key, String(k + 1));
    default:
      return assertNever(v);
  }
}

/** A plain input as one «parameters» row, by what it is given. */
function plainRow(i: InputRow): ClassRow {
  const key = `p-${i.name}`;
  const typeTip = i.type.length > 0 ? `type ${i.type}` : undefined;
  const v = i.value;
  switch (v.kind) {
    case 'literal':
      return { key, name: i.name, value: valueSummary(v.value), valueTip: typeTip };
    case 'ref':
      return { key, name: i.name, value: argValueText(v), valueTip: REF_TIP };
    case 'omitted':
      return { key, name: i.name, value: 'omitted', tone: 'muted', valueTip: typeTip };
    case 'unbound':
      return owedRow(key, i.name);
    default:
      return assertNever(v);
  }
}

/** The «result» box the step must return, if it states an outcome (a browser step states none). */
function resultBox(row: StimulusRow): ClassBoxSpec | undefined {
  const resultTitle = row.resultType.length > 0 ? readableType(row.resultType) : 'Result';
  const e = row.expect;
  switch (e.kind) {
    case 'returns':
      return {
        id: 'result',
        role: 'output',
        stereotype: '«result» must come back',
        title: resultTitle,
        titleTip: row.resultType,
        rows: rowsFromValue(e.value, 'value'),
      };
    case 'fails':
      return {
        id: 'result',
        role: 'error',
        stereotype: '«error» it must fail with',
        title: e.code.length > 0 ? e.code : 'any error',
        rows: [],
      };
    case 'succeeds':
      return {
        id: 'result',
        role: 'output',
        stereotype: '«result»',
        title: resultTitle,
        rows: [{ key: 'none', name: 'succeeds', value: 'without an error', tone: 'muted' }],
      };
    case 'missing':
      return {
        id: 'result',
        role: 'output',
        stereotype: '«result»',
        title: resultTitle,
        rows: [owedRow('owed', 'expected', 'a result or an error — not bound yet')],
      };
    case 'none':
      // A browser step states no outcome of its own: the page shows it.
      return undefined;
    default:
      return assertNever(e);
  }
}

export function stimulusDiagram(row: StimulusRow): StimulusDiagram {
  const left: ClassBoxSpec[] = [
    {
      id: 'caller',
      role: 'caller',
      stereotype: partyStereotype(row.caller),
      title: row.caller.name,
      rows: row.principal.length > 0 ? [{ key: 'as', name: 'runs as', value: row.principal }] : [],
      emptyText:
        row.via.length > 0 ? `also via ${row.via.map((v) => v.name).join(', ')}` : undefined,
    },
  ];

  // Plain values share one «parameters» class; a structured literal is its own; a
  // SEQUENCE of one param ("action 1", "action 2"…) is one class with a numbered row per step.
  const plain: ClassRow[] = [];
  const done = new Set<string>();
  for (const i of row.inputs) {
    if (done.has(i.name)) continue;
    const seq = sequenceOf(row.inputs, i.name);
    if (seq !== undefined) {
      for (const m of seq.members) done.add(m.name);
      left.push({
        id: `in-${seq.base}`,
        role: 'input',
        stereotype: `«${i.type.length > 0 ? readableType(i.type) : 'value'}» ${String(seq.members.length)} steps, in order`,
        title: `${seq.base} sequence`,
        titleTip: i.type,
        rows: seq.members.map(sequenceRow),
      });
      continue;
    }
    if (i.value.kind === 'literal' && isRecordValue(i.value.value)) {
      left.push({
        id: `in-${i.name}`,
        role: 'input',
        stereotype: `«${i.type.length > 0 ? readableType(i.type) : 'value'}» passed as ${i.name}`,
        title: i.name,
        titleTip: i.type,
        rows: rowsFromValue(i.value.value, i.name),
      });
    } else {
      plain.push(plainRow(i));
    }
  }
  if (plain.length > 0) {
    left.splice(1, 0, {
      id: 'params',
      role: 'input',
      stereotype: '«parameters» plain values passed in',
      title: 'Inputs',
      rows: plain,
    });
  }
  if (row.ui !== undefined) left.push(gestureBox(row.ui));
  if (row.inputs.length === 0 && row.ui === undefined) {
    left.push({
      id: 'params',
      role: 'input',
      stereotype: '«parameters»',
      title: 'No inputs',
      rows: [],
      emptyText: 'the contract states none',
    });
  }

  const right: ClassBoxSpec[] = [];
  const result = resultBox(row);
  if (result !== undefined) right.push(result);
  if (row.ui !== undefined) right.push(seesBox(row.ui));
  row.probes.forEach((p, i) => right.push(probeBox(`probe-${String(i)}`, p)));
  row.replies.forEach((r, i) => right.push(replyBox(r, `out-${String(i)}`)));
  // A probe hangs off the box right above it, on a dotted edge.
  right.forEach((b, i) => {
    if (right[i + 1]?.role === 'proof') b.provedBelow = true;
  });

  const op = row.op.length > 0 ? row.op : 'operation not resolved';
  const passed = left.filter((b) => b.role === 'input' && b.rows.length > 0);
  const detail = [
    passed.length > 0
      ? `takes ${passed.map((b) => (b.id === 'params' ? b.rows.map((r) => r.name).join(', ') : b.title)).join(', ')}`
      : 'takes nothing',
    row.resultType.length > 0
      ? `returns ${readableType(row.resultType)}`
      : 'returns nothing stated',
  ].join(' · ');

  const said = (b: ClassBoxSpec): string =>
    `${b.stereotype.replace(/[«»]/g, '')} ${b.title}${
      b.rows.length > 0
        ? `: ${b.rows.map((r) => `${r.name} ${r.value ?? ''}`.trim()).join(', ')}`
        : ''
    }`;
  const summary =
    `${row.caller.name} calls ${row.target.name} ${op}` +
    `${row.principal.length > 0 ? ` as ${row.principal}` : ''}. ` +
    `Passed in: ${left.slice(1).map(said).join('; ') || 'nothing'}. ` +
    `Expected: ${right.map(said).join('; ') || 'no outcome of its own'}.`;

  return {
    left,
    right,
    iface: {
      stereotype: `«interface» ${partyStereotype(row.target).replace(/[«»]/g, '')}`.trim(),
      title: row.target.name,
      op,
      detail,
    },
    summary,
  };
}
