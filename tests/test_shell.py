#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Unit and native GTK3/WebKit2 shell tests for NOCA Studio."""

import os
import sys
import unittest

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.join(ROOT, "internal", "studio"))
import shell  # noqa: E402


class TestLookingGlassShell(unittest.TestCase):
    def test_build_embedded_looking_glass_argv(self):
        argv = shell.build_looking_glass_argv(
            "/usr/local/bin/looking-glass-client",
            "/dev/shm/vmfe-kvmfr-win11",
            5901,
            "noca-lg-embed-win11",
            1280,
            720,
            fullscreen_exclusive=False,
        )
        self.assertIn("-f", argv)
        self.assertIn("/dev/shm/vmfe-kvmfr-win11", argv)
        self.assertIn("lgmp:shmDevice=/dev/shm/vmfe-kvmfr-win11", argv)
        self.assertIn("lgmp:allowDMA=no", argv)
        self.assertIn("5901", argv)
        self.assertIn("win:borderless=yes", argv)
        self.assertIn("win:size=1280x720", argv)
        self.assertIn("win:fpsMin=-1", argv)
        self.assertIn("input:captureOnly=no", argv)
        self.assertIn("input:captureOnFocus=yes", argv)
        self.assertIn("spice:input=yes", argv)
        self.assertIn("input:scaleCursor=yes", argv)
        self.assertIn("97", argv)  # KEY_RIGHTCTRL exclusive mouse capture toggle
        self.assertNotIn("-F", argv)

    def test_build_exclusive_fullscreen_looking_glass_argv(self):
        argv = shell.build_looking_glass_argv(
            "/usr/local/bin/looking-glass-client",
            "/dev/shm/vmfe-kvmfr-win11",
            5902,
            "noca-lg-embed-win11",
            1920,
            1080,
            fullscreen_exclusive=True,
        )
        self.assertIn("-F", argv)
        self.assertIn("input:captureOnFocus=yes", argv)
        self.assertIn("input:grabKeyboard=yes", argv)

    def test_embedder_handles_missing_shm_gracefully(self):
        events = []
        emb = shell.X11Embedder(0, lambda vm, st, detail="": events.append((vm, st, detail)))
        ok = emb.embed_lg("win-test", "/dev/shm/does-not-exist-noca-test", 5900, {"x": 0, "y": 0, "width": 640, "height": 480}, None)
        self.assertFalse(ok)
        self.assertEqual(len(events), 1)
        self.assertEqual(events[0][0], "win-test")
        self.assertEqual(events[0][1], "error")

    def test_sync_batch_noop_without_procs(self):
        emb = shell.X11Embedder(0, lambda *_: None)
        emb.sync_batch([{"vm": "missing", "x": 10, "y": 20, "width": 800, "height": 600, "visible": True}])
        emb.set_all_visible(False)
        emb.stop_all()


if __name__ == "__main__":
    unittest.main()
