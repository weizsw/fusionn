#!/usr/bin/env python3
"""Tests for DuoSubs logfmt color resolution and rendering."""

import datetime
import io
import logging
import os
import re
import unittest
from unittest import mock

import logfmt

_PINNED_TZ = mock.patch.dict(os.environ, {"TZ": "Asia/Shanghai"})


def setUpModule():
    _PINNED_TZ.start()


def tearDownModule():
    _PINNED_TZ.stop()


FIXED_MOMENT = datetime.datetime(
    2026, 7, 1, 14, 20, 3, 456000, tzinfo=datetime.timezone(datetime.timedelta(hours=8))
)


def fixed_line(**kwargs):
    kwargs.setdefault("moment", FIXED_MOMENT)
    return logfmt.format_line(**kwargs)


class _FakeTTY(io.StringIO):
    def isatty(self):
        return True


class ColorTest(unittest.TestCase):
    STRIP_SGR = re.compile(r"\x1b\[[0-9;]*m")

    def setUp(self):
        self.root = logging.getLogger()
        self.original_handlers = list(self.root.handlers)
        self.original_level = self.root.level
        self.original_state = dict(logfmt._state)

    def tearDown(self):
        self.root.handlers[:] = self.original_handlers
        self.root.setLevel(self.original_level)
        logfmt._state.clear()
        logfmt._state.update(self.original_state)

    def test_resolve_color_values(self):
        buf = io.StringIO()
        cases = [
            (None, None, False, None),
            ("", None, False, None),
            ("   ", None, False, None),
            ("never", None, False, None),
            ("FALSE", None, False, None),
            ("0", None, False, None),
            ("off", None, False, None),
            ("no", None, False, None),
            ("always", None, True, None),
            ("ALWAYS", None, True, None),
            (" true ", None, True, None),
            ("1", None, True, None),
            ("on", None, True, None),
            ("yes", None, True, None),
            ("always", "1", True, None),
            ("auto", None, False, None),
            ("rainbow", None, False, "rainbow"),
            ("LOUD", None, False, "LOUD"),
        ]
        for env_val, no_color, want_enabled, want_invalid in cases:
            with self.subTest(env_val=env_val, no_color=no_color):
                env = {}
                if env_val is not None:
                    env["LOG_COLOR"] = env_val
                if no_color is not None:
                    env["NO_COLOR"] = no_color
                with mock.patch.dict(os.environ, env, clear=True):
                    self.assertEqual(logfmt.resolve_color(stream=buf), (want_enabled, want_invalid))

        tty = _FakeTTY()
        with mock.patch.dict(os.environ, {"LOG_COLOR": "auto"}, clear=True):
            self.assertEqual(logfmt.resolve_color(stream=tty), (True, None))
        with mock.patch.dict(os.environ, {"LOG_COLOR": "auto", "NO_COLOR": ""}, clear=True):
            self.assertEqual(logfmt.resolve_color(stream=tty), (True, None))
        with mock.patch.dict(os.environ, {"LOG_COLOR": "auto", "NO_COLOR": "1"}, clear=True):
            self.assertEqual(logfmt.resolve_color(stream=tty), (False, None))

        self.assertEqual(logfmt.resolve_color(color=True), (True, None))
        self.assertEqual(logfmt.resolve_color(color=False), (False, None))

    def test_format_line_colored_exact_sgr_and_strip_invariant(self):
        fields = {
            "job_id": "abc",
            "stage": "translation",
            "retry": 1,
            "error": "provider timeout",
        }
        colored = fixed_line(
            level=logging.WARNING,
            component="translator",
            event="translation_retry",
            msg="Translation will retry",
            fields=fields,
            color=True,
        )
        want_colored = (
            "\x1b[90m2026-07-01T14:20:03.456\x1b[0m "
            "\x1b[33mWARN\x1b[0m "
            "\x1b[90mcomponent=\x1b[0m\x1b[36mtranslator\x1b[0m "
            "\x1b[90mevent=\x1b[0m\x1b[35mtranslation_retry\x1b[0m "
            "\x1b[90mjob_id=\x1b[0mabc "
            "\x1b[90mstage=\x1b[0mtranslation "
            '\x1b[90merror=\x1b[0m\x1b[31m"provider timeout"\x1b[0m '
            "\x1b[90mretry=\x1b[0m1 "
            '\x1b[90mmsg=\x1b[0m\x1b[1m"Translation will retry"\x1b[0m'
        )
        self.assertEqual(colored, want_colored)

        plain = fixed_line(
            level=logging.WARNING,
            component="translator",
            event="translation_retry",
            msg="Translation will retry",
            fields=fields,
        )
        self.assertEqual(self.STRIP_SGR.sub("", colored), plain)

    def test_format_line_colored_levels_and_escaped_input(self):
        for level, span in (
            (logging.DEBUG, "\x1b[36mDEBUG\x1b[0m"),
            (logging.INFO, "\x1b[32mINFO\x1b[0m"),
            (logging.WARNING, "\x1b[33mWARN\x1b[0m"),
            (logging.ERROR, "\x1b[1;31mERROR\x1b[0m"),
            (logging.CRITICAL, "\x1b[1;31mERROR\x1b[0m"),
        ):
            with self.subTest(level=level):
                colored = fixed_line(level=level, component="c", event="e", msg="m", color=True)
                self.assertIn(f" {span} ", colored)
                plain = fixed_line(level=level, component="c", event="e", msg="m")
                self.assertEqual(self.STRIP_SGR.sub("", colored), plain)

        tricky_fields = {"error": "boom\x1b[31m\nnext", "api_key": "sk-secret123456"}
        colored = fixed_line(
            level=logging.ERROR, component="c", event="e", msg="line1\nline2", fields=tricky_fields, color=True
        )
        plain = fixed_line(
            level=logging.ERROR, component="c", event="e", msg="line1\nline2", fields=tricky_fields
        )
        self.assertNotIn("\n", colored)
        self.assertEqual(self.STRIP_SGR.sub("", colored), plain)

    def test_configure_log_color_and_reconfigure(self):
        stream = io.StringIO()
        with mock.patch.dict(os.environ, {"LOG_COLOR": "always"}, clear=True):
            logger = logfmt.configure(service=logfmt.SERVICE, component="service", stream=stream)
            logger.info("merge_started", "Merge started", request_id="r1")
            logging.getLogger("third-party").warning("problem")
        out = stream.getvalue()
        self.assertIn("\x1b[32mINFO\x1b[0m", out)
        self.assertIn("\x1b[33mWARN\x1b[0m", out)
        self.assertNotIn("config_invalid", out)

        stream2 = io.StringIO()
        with mock.patch.dict(os.environ, {"LOG_COLOR": "never"}, clear=True):
            logger = logfmt.configure(service=logfmt.SERVICE, component="service", stream=stream2)
            logger.info("merge_started", "Merge started")
        self.assertNotIn("\x1b[", stream2.getvalue())

        stream3 = io.StringIO()
        with mock.patch.dict(os.environ, {"LOG_COLOR": "always"}, clear=True):
            logger = logfmt.configure(service=logfmt.SERVICE, component="service", stream=stream3, color=False)
            logger.info("merge_started", "Merge started")
        self.assertNotIn("\x1b[", stream3.getvalue())

    def test_invalid_log_color_disables_color_and_warns(self):
        stream = io.StringIO()
        with mock.patch.dict(os.environ, {"LOG_COLOR": "banana"}, clear=True):
            logger = logfmt.configure(service=logfmt.SERVICE, component="service", stream=stream)
            logger.info("merge_started", "Merge started")
        out = stream.getvalue()
        self.assertNotIn("\x1b[", out)
        self.assertIn(
            'WARN component=service event=config_invalid log_color=banana msg="Invalid LOG_COLOR, disabling colors"',
            out,
        )


if __name__ == "__main__":
    unittest.main()
