import importlib.util
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("publication_audit", Path(__file__).resolve().parent / "publication_audit.py")
audit = importlib.util.module_from_spec(spec)
spec.loader.exec_module(audit)
inspect = audit.inspect


class PublicationTests(unittest.TestCase):
    def test_detects_private_artifacts_and_sensitive_text_without_returning_values(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            fixture = root / "fixture.txt"
            samples = (("-----BEGIN " + "PRIVATE KEY-----", "private-key material"),
                       ("/home/" + "example/checkout", "personal home path"),
                       ("sample" + "@" + "example.net", "email address"))
            for content, label in samples:
                fixture.write_text(content)
                self.assertIn((1, label), inspect(fixture))
                self.assertNotIn(content, str(inspect(fixture)))
            for filename in ("accounts.sqlite3", "COMMON.LIN", "asset-cache.data"):
                artifact = root / filename
                artifact.write_bytes(b"fixture")
                self.assertEqual(inspect(artifact), [(0, "private/runtime artifact filename")])
            fixture.write_text("Use documentation address 192.0.2.10 and loopback 127.0.0.1.")
            self.assertEqual(inspect(fixture), [])
            fixture.write_text("A relay port marker is 198.18.126.146.")
            self.assertEqual(inspect(fixture), [])
            fixture.write_text("A routable address is " + "198." + "20.0.1.")
            self.assertEqual(inspect(fixture), [(1, "non-example network address")])
