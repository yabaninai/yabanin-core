import unittest
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from check_rule_preview_tap import NAME, valid


class PreviewTapTest(unittest.TestCase):
    def test_exact_result(self):
        good = f'ok 1 - {NAME}\n1..1\n# tests 1\n# pass 1\n# fail 0\n# skipped 0\n'
        self.assertTrue(valid(good))
        for bad in (good.replace('# tests 1', '# tests 10'),
                    good.replace('# pass 1', '# pass 10'),
                    good.replace('# skipped 0', '# skipped 1'),
                    good.replace(NAME, NAME + ' # SKIP'),
                    good + f'ok 2 - {NAME}\n',
                    good.replace('ok 1', 'not ok 1'),
                    good.replace('1..1', '1..0')):
            with self.subTest(bad=bad):
                self.assertFalse(valid(bad))


if __name__ == '__main__':
    unittest.main()
