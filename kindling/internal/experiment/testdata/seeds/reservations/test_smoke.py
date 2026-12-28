import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


class SmokeTest(unittest.TestCase):
    def test_public_status(self):
        # Reject a seed that cannot query an empty book through its command.
        command = Path(__file__).with_name("reservations.py")
        with tempfile.TemporaryDirectory() as directory:
            result = subprocess.run(
                [sys.executable, "-B", str(command), directory, "status", "example"],
                capture_output=True,
                text=True,
                timeout=10,
            )
        self.assertEqual((result.returncode, result.stdout, result.stderr),
                         (0, "missing\n", ""))
