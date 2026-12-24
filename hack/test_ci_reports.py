import copy
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
import collect_test_diagnostics as diagnostics
import report_tests

ROOT = Path(__file__).resolve().parents[1]


class ReportsTest(unittest.TestCase):
    def test_real_dry_run_coverage_and_rejected_mutations(self):
        items = report_tests.specs(ROOT / 'artifacts/reports/coverage.json')
        manifest = json.loads((ROOT / 'hack/ci-shards.json').read_text())
        expected = sum(group['specs'] for group in manifest['groups'])
        self.assertEqual(report_tests.validate(items, manifest), expected)
        with self.assertRaises(ValueError):
            report_tests.validate(items[:-1], manifest)
        changed = copy.deepcopy(items)
        changed[0]['LeafNodeLabels'] = ['shard-999']
        with self.assertRaises(ValueError):
            report_tests.validate(changed, manifest)

    def test_summary_excludes_skipped_and_orders_by_duration(self):
        def spec(name, state, duration):
            return dict(LeafNodeText=name, ContainerHierarchyTexts=['group'], State=state, RunTime=duration)
        text = report_tests.summary([spec('fast', 'passed', 1000000000), spec('slow', 'failed', 2000000000), spec('skip', 'skipped', 0)])
        self.assertLess(text.index('slow'), text.index('fast'))
        self.assertNotIn('skip', text)

    def test_public_summary_excludes_all_free_text(self):
        with tempfile.TemporaryDirectory() as directory:
            report = Path(directory) / 'report.json'
            spec = dict(LeafNodeType='It', State='failed', RunTime=1000000000,
                        LeafNodeText='PRIVATE', ContainerHierarchyTexts=['PRIVATE'],
                        Failure={'Message': 'PRIVATE'}, CapturedStdOutErr='PRIVATE')
            report.write_text(json.dumps([{'SpecReports': [spec, dict(spec, State='passed'),
                                                       dict(spec, State='PRIVATE')]}]))
            for expected in ['Passed: 1; failed: 1; skipped: 0; other: 1', 'Report unavailable',
                             'Report unavailable']:
                result = subprocess.run(['python3', ROOT / 'hack/report_tests.py', report, '--public'],
                                        capture_output=True, text=True)
                self.assertEqual((result.returncode, result.stdout, result.stderr), (0, expected + '\n', ''))
                if expected.startswith('Passed'):
                    report.write_text('PRIVATE')
                else:
                    report.unlink(missing_ok=True)

    def test_diagnostics_timeout_does_not_mask_failure(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(diagnostics.subprocess, 'run', side_effect=subprocess.TimeoutExpired('kubectl', 12)) as run:
            config = Path(directory) / 'private-config'
            config.touch()
            diagnostics.collect(directory, config, extended=True)
            self.assertEqual(len(list(Path(directory).glob('*.txt'))), 7)
            for call in run.call_args_list:
                self.assertIn('--context=kind-kubegres', call.args[0])
                self.assertIn(f'--kubeconfig={config}', call.args[0])
                self.assertEqual(call.kwargs['timeout'], 12)

    def test_missing_diagnostics_config_never_invokes_kubectl(self):
        with tempfile.TemporaryDirectory() as directory, patch.object(diagnostics.subprocess, 'run') as run:
            with self.assertRaises(FileNotFoundError):
                diagnostics.collect(directory, Path(directory) / 'missing')
            run.assert_not_called()


if __name__ == '__main__':
    unittest.main()
