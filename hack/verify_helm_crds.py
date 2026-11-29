#!/usr/bin/env python3
"""Compare the rendered Helm CRDs with the controller-generated source."""

from pathlib import Path
import sys

import yaml


def load_crds(documents):
    crds = {}
    for doc in documents:
        if not doc or doc.get('kind') != 'CustomResourceDefinition':
            continue
        name = doc['metadata']['name']
        if name in crds:
            raise SystemExit(f'Duplicate CRD: {name}')
        crds[name] = doc
    return crds


def main():
    bases = Path(__file__).resolve().parents[1] / 'config/crd/bases'
    expected = load_crds(yaml.safe_load(path.read_text()) for path in sorted(bases.glob('*.yaml')))
    if not expected:
        raise SystemExit('No canonical CRDs found')
    actual = load_crds(yaml.safe_load_all(sys.stdin))
    missing = sorted(expected.keys() - actual.keys())
    unexpected = sorted(actual.keys() - expected.keys())
    different = sorted(name for name in expected.keys() & actual.keys() if expected[name] != actual[name])
    if missing or unexpected or different:
        raise SystemExit(f'Helm CRD mismatch: missing={missing}; unexpected={unexpected}; different={different}')
    print(f'Helm includes all {len(expected)} canonical CRDs')


if __name__ == '__main__':
    main()
