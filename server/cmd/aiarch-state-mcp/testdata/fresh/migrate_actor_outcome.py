#!/usr/bin/env python3
"""Migrates a run*.project.json fixture (or a fresh-systems <name>.predecessors.json) to conform to
UC-ACTOR-UNSERVED (framework-go methodcheck, PLAT 333f0612): every declared actor of a use case
somebody initiates is shown an outcome, a sendSignal linked to it. See README.md. Idempotent.

    ./migrate_actor_outcome.py <fixture>.json

These recordings draw no sendSignal at all: the outcome the caller sees is a note in its lane (or
nothing), so no declared actor is told anything. Per use case the rule judges (trigger clientAction,
an activity diagram, at least one declared actor and at least one node already linked to one), for
each declared actor that is not of kind "system" and is linked to no sendSignal:

  - a sendSignal node "out-<actor id>" is drawn in the actor's lane (roleName = its role), linked
    to it (linkedActorId = its id), labelled with what it is told: the list as its request left it
  - it is chained in right before the diagram's end node: every edge into the end now enters the
    first new sendSignal, the new sendSignals follow one another in the use case's declaration
    order of its actors, and the last flows into the end (controlFlow, no guard)
  - a diagram with several end nodes gets the chain before each, its ids suffixed "-<end id>"

Nothing else is touched: existing nodes, existing edges other than their "to" into an end node,
dynamic views, contracts and plans. The file is edited as TEXT at the positions the parse found,
because some fixtures mix literal and \\u-escaped non-ASCII (a JSON round trip would rewrite bytes
the migration does not own).
"""
import json
import sys

LABEL = 'Told how its request ended: the list as the request left it'


class Span:
    __slots__ = ('start', 'end', 'value', 'kids')

    def __init__(self, start, end, value, kids):
        self.start, self.end, self.value, self.kids = start, end, value, kids


def parse(text):
    """A JSON parse that keeps each value's [start, end) offsets: kids is a dict (object) or list."""
    ws = ' \t\r\n'

    def skip(i):
        while text[i] in ws:
            i += 1
        return i

    def value(i):
        i = skip(i)
        c = text[i]
        if c == '{':
            kids, j = {}, skip(i + 1)
            if text[j] == '}':
                return Span(i, j + 1, None, kids)
            while True:
                k = value(j)
                j = skip(k.end)
                assert text[j] == ':'
                v = value(j + 1)
                kids[k.value] = v
                j = skip(v.end)
                if text[j] == '}':
                    return Span(i, j + 1, None, kids)
                assert text[j] == ','
                j = skip(j + 1)
        if c == '[':
            kids, j = [], skip(i + 1)
            if text[j] == ']':
                return Span(i, j + 1, None, kids)
            while True:
                v = value(j)
                kids.append(v)
                j = skip(v.end)
                if text[j] == ']':
                    return Span(i, j + 1, None, kids)
                assert text[j] == ','
                j = skip(j + 1)
        dec = json.JSONDecoder()
        v, end = dec.raw_decode(text, i)
        return Span(i, end, v, None)

    return value(0)


def col(text, pos):
    return pos - (text.rfind('\n', 0, pos) + 1)


def render(obj, indent, unit):
    """obj as the fixture writes an object: one key per line, at indent+unit, closing at indent."""
    pad, inner = ' ' * indent, ' ' * (indent + unit)
    lines = [f'{inner}{json.dumps(k)}: {json.dumps(v)}' for k, v in obj.items()]
    return '{\n' + ',\n'.join(lines) + '\n' + pad + '}'


def main(path):
    text = open(path, encoding='utf-8').read()
    doc = json.loads(text)
    root = parse(text)
    decisions = root.kids['slots'].kids['4'].kids['model'].kids['decisions'].kids
    edits = []  # (start, end, replacement)
    added = 0
    for di, d in enumerate(doc['slots']['4']['model']['decisions']):
        uc = d['useCase']
        act = uc.get('activity')
        if not act or uc.get('trigger') != 'clientAction':
            continue
        actors, seen = [], set()
        for a in uc['actors']:
            if a.get('id') and a['id'] not in seen and a.get('kind') != 'system':
                seen.add(a['id'])
                actors.append(a)
        ids = {a['id'] for a in uc['actors'] if a.get('id')}
        door = any(n['kind'] not in ('sendSignal', 'note', 'start', 'end', 'merge', 'fork', 'join')
                   and ((n.get('linkedActorId') or '') in ids or (n.get('decidedBy') or '') in ids)
                   for n in act['nodes'])
        if not ids or not door:
            continue
        told = {n.get('linkedActorId') for n in act['nodes'] if n['kind'] == 'sendSignal'}
        unserved = [a for a in actors if a['id'] not in told]
        if not unserved:
            continue
        ends = [n['id'] for n in act['nodes'] if n['kind'] == 'end']
        taken = {n['id'] for n in act['nodes']}
        aspan = decisions[di].kids['useCase'].kids['activity']
        nspan, espan = aspan.kids['nodes'], aspan.kids['edges']
        new_nodes, new_edges = [], []
        for end in ends:
            chain = []
            for a in unserved:
                nid = f"out-{a['id']}" if len(ends) == 1 else f"out-{a['id']}-{end}"
                assert nid not in taken, (path, uc['id'], nid)
                taken.add(nid)
                chain.append(nid)
                new_nodes.append({'id': nid, 'kind': 'sendSignal', 'label': LABEL,
                                  'roleName': a['role'], 'linkedActorId': a['id']})
            for ei, e in enumerate(act['edges']):
                if e['to'] == end:
                    s = espan.kids[ei].kids['to']
                    edits.append((s.start, s.end, json.dumps(chain[0])))
            for a, b in zip(chain, chain[1:] + [end]):
                new_edges.append({'from': a, 'to': b, 'kind': 'controlFlow', 'guard': ''})
        for span, objs in ((nspan, new_nodes), (espan, new_edges)):
            last = span.kids[-1]
            ind = col(text, last.start)
            # the unit is the distance from the element's brace to its first key's line indent
            first_key_line = text.index('\n', last.start) + 1
            unit = len(text[first_key_line:]) - len(text[first_key_line:].lstrip(' ')) - ind
            sep = ',\n' + ' ' * ind
            edits.append((last.end, last.end, ''.join(sep + render(o, ind, unit) for o in objs)))
        added += len(new_nodes)
    for start, end, rep in sorted(edits, key=lambda e: e[0], reverse=True):
        text = text[:start] + rep + text[end:]
    json.loads(text)  # still JSON
    open(path, 'w', encoding='utf-8').write(text)
    print(f'{path}: {added} sendSignal nodes added')


if __name__ == '__main__':
    for p in sys.argv[1:]:
        main(p)
