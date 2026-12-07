"""只导入纯证据规则，不运行真实数据库、网络或工具入口。"""
import importlib.util
import pathlib
import unittest


source = pathlib.Path(__file__).resolve().parents[1] / 'normal-import-e2e/collect-remaining.py'
spec = importlib.util.spec_from_file_location('remaining_evidence_rules', source)
rules = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rules)


def report(name='var/dev/ldp_agent/ldp_agent.exe', digest='synthetic-before'):
    return {'binaries': [{'path': name, 'sha256': digest}]}


class NamingEvidenceTests(unittest.TestCase):
    def test_unique_new_agent_changed(self):
        rules.assert_agent_binary_changed(report(), report(digest='synthetic-after'))

    def test_windows_separator_is_normalized(self):
        rules.assert_agent_binary_changed(report(name=r'var\dev\ldp_agent\ldp_agent.exe'), report(digest='synthetic-after'))

    def test_missing_or_legacy_evidence_is_rejected(self):
        for invalid in [{'binaries': []}, report(name='var/dev/ldp_agent/agent.exe')]:
            with self.subTest(invalid=invalid):
                with self.assertRaises(AssertionError):
                    rules.assert_agent_binary_changed(report(), invalid)
                with self.assertRaises(AssertionError):
                    rules.assert_agent_binary_changed(invalid, report(digest='synthetic-after'))

    def test_duplicate_evidence_is_rejected(self):
        duplicate = {'binaries': report()['binaries'] * 2}
        with self.assertRaises(AssertionError):
            rules.assert_agent_binary_changed(report(), duplicate)
        with self.assertRaises(AssertionError):
            rules.assert_agent_binary_changed(duplicate, report(digest='synthetic-after'))

    def test_same_bytes_are_rejected(self):
        with self.assertRaises(AssertionError):
            rules.assert_agent_binary_changed(report(), report())

    def test_different_installation_is_rejected(self):
        with self.assertRaises(AssertionError):
            rules.assert_agent_binary_changed(report(), report(name='other/ldp_agent.exe', digest='synthetic-after'))


if __name__ == '__main__':
    unittest.main()
