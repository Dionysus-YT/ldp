"""独立验证 Agent 构建证据，不依赖真实验收环境。"""
import pathlib
import unittest


def assert_agent_binary_changed(before, after):
    """要求前后各有唯一的新命名 Agent 证据，缺失或重复均拒绝，避免空集合误通过。"""
    def select(report):
        rows = [row for row in report['binaries']
                if pathlib.PurePosixPath(row['path'].replace('\\', '/')).name == 'ldp_agent.exe']
        assert len(rows) == 1, '必须包含唯一的 ldp_agent.exe 构建证据'
        return rows[0]

    previous, current = select(before), select(after)
    assert previous['path'].replace('\\', '/') == current['path'].replace('\\', '/'), 'Agent 证据路径不匹配'
    assert previous['sha256'] != current['sha256'], 'Agent 二进制未更新'


def report(name='var/dev/ldp_agent/ldp_agent.exe', digest='synthetic-before'):
    return {'binaries': [{'path': name, 'sha256': digest}]}


class NamingEvidenceTests(unittest.TestCase):
    def test_unique_new_agent_changed(self):
        assert_agent_binary_changed(report(), report(digest='synthetic-after'))

    def test_windows_separator_is_normalized(self):
        assert_agent_binary_changed(report(name=r'var\dev\ldp_agent\ldp_agent.exe'), report(digest='synthetic-after'))

    def test_missing_or_legacy_evidence_is_rejected(self):
        for invalid in [{'binaries': []}, report(name='var/dev/ldp_agent/agent.exe')]:
            with self.subTest(invalid=invalid):
                with self.assertRaises(AssertionError):
                    assert_agent_binary_changed(report(), invalid)
                with self.assertRaises(AssertionError):
                    assert_agent_binary_changed(invalid, report(digest='synthetic-after'))

    def test_duplicate_evidence_is_rejected(self):
        duplicate = {'binaries': report()['binaries'] * 2}
        with self.assertRaises(AssertionError):
            assert_agent_binary_changed(report(), duplicate)
        with self.assertRaises(AssertionError):
            assert_agent_binary_changed(duplicate, report(digest='synthetic-after'))

    def test_same_bytes_are_rejected(self):
        with self.assertRaises(AssertionError):
            assert_agent_binary_changed(report(), report())

    def test_different_installation_is_rejected(self):
        with self.assertRaises(AssertionError):
            assert_agent_binary_changed(report(), report(name='other/ldp_agent.exe', digest='synthetic-after'))


if __name__ == '__main__':
    unittest.main()
