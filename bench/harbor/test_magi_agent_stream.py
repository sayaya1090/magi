"""Regression tests for streaming >64 KiB JSONL lines through Harbor's DockerEnvironment.

Harbor's DockerEnvironment._collect_streamed_output iterates `async for raw_line in process.stdout`,
which uses asyncio's default 64 KiB StreamReader buffer limit. Any single line over 64 KiB raises
LimitOverrunError -> ValueError and deadlocks inside _terminate_process until the trial timeout.
"""

import asyncio
import contextlib
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path

from harbor.environments.docker.docker import DockerEnvironment
from harbor.models.agent.context import AgentContext

from bench.harbor.eventsink import EventSink, usage_from_logs
from bench.harbor.magi_agent import MagiAgent, _chunked_streamed_output


async def _spawn_python(code: str) -> asyncio.subprocess.Process:
    return await asyncio.create_subprocess_exec(
        sys.executable,
        "-c",
        code,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.STDOUT,
    )


class _DummyDockerEnv:
    """Minimal stand-in exposing DockerEnvironment's streamed collector interface."""

    _collect_streamed_output = staticmethod(DockerEnvironment._collect_streamed_output)
    _terminate_process = staticmethod(DockerEnvironment._terminate_process)


class ChunkedStreamedOutputTest(unittest.IsolatedAsyncioTestCase):
    async def test_harbor_default_streamed_output_fails_over_64kib(self):
        """Reproduce Harbor's 64 KiB readline LimitOverrunError on a single 150 KiB JSONL line."""
        code = (
            "import json, sys; "
            "sys.stdout.write(json.dumps({'type': 'council.verdict', 'data': {'thought': 'a' * 150000}}) + '\\n'); "
            "sys.stdout.flush()"
        )
        proc = await _spawn_python(code)

        async def _sink(_text: str, _stream: object) -> None:
            pass

        with self.assertRaisesRegex(ValueError, "chunk exceed the limit"):
            await DockerEnvironment._collect_streamed_output(
                proc, timeout_sec=10, stdin_data=None, on_output=_sink
            )

    async def test_chunked_streamed_output_handles_150kib_utf8_line_and_restores_env(self):
        """A >150 KiB JSONL line with multi-byte UTF-8 across the 64 KiB boundary streams cleanly."""
        # Craft a payload where 3-byte UTF-8 ('가') crosses the 65,536-byte chunk boundary.
        payload = "x" * 65500 + "가나다라마바사" * 15000
        verdict_event = {
            "seq": 84,
            "type": "council.verdict",
            "ts": "2026-12-15T06:56:58Z",
            "data": {"round": 1, "member": "Melchior", "decision": "done", "thought": payload},
        }
        finished_event = {
            "seq": 113,
            "type": "turn.finished",
            "ts": "2026-12-15T07:37:51Z",
            "data": {"usage": {"in": 1000, "out": 200, "cached": 500, "cacheReported": True}},
        }
        code = (
            "import sys; "
            f"sys.stdout.write({json.dumps(verdict_event, ensure_ascii=False)!r} + '\\n'); "
            f"sys.stdout.write({json.dumps(finished_event)!r} + '\\n'); "
            "sys.stderr.write('magi: tokens in 1000 / out 200\\n'); "
            "sys.stdout.flush(); sys.stderr.flush()"
        )
        env = _DummyDockerEnv()
        ev_buf, tr_buf = io.StringIO(), io.StringIO()
        sink = EventSink(events=ev_buf, transcript=tr_buf)

        async def _on_output(text: str, _stream: object) -> None:
            sink.feed(text)

        proc = await _spawn_python(code)
        with _chunked_streamed_output(env):
            self.assertIn("_collect_streamed_output", env.__dict__)
            res = await env._collect_streamed_output(
                proc, timeout_sec=10, stdin_data=None, on_output=_on_output
            )
        sink.close()

        # Context exit restores the instance cleanly without leaving a monkey-patch behind.
        self.assertNotIn("_collect_streamed_output", env.__dict__)
        self.assertEqual(res.return_code, 0)
        self.assertIsNotNone(res.stdout)

        events = [json.loads(line) for line in ev_buf.getvalue().splitlines() if line.strip()]
        self.assertEqual([e["type"] for e in events], ["council.verdict", "turn.finished"])
        self.assertEqual(events[0]["data"]["thought"], payload)
        self.assertNotIn("\ufffd", events[0]["data"]["thought"])

        spent = usage_from_logs(tr_buf.getvalue(), ev_buf.getvalue().splitlines())
        self.assertEqual(spent["n_input_tokens"], 1000)
        self.assertEqual(spent["n_output_tokens"], 200)
        self.assertEqual(spent["n_cache_tokens"], 500)

    async def test_chunked_streamed_output_enforces_timeout_and_restores_on_error(self):
        env = _DummyDockerEnv()
        proc = await _spawn_python("import time; time.sleep(30)")

        async def _sink(_text: str, _stream: object) -> None:
            pass

        with self.assertRaisesRegex(RuntimeError, "timed out"):
            with _chunked_streamed_output(env):
                await env._collect_streamed_output(
                    proc, timeout_sec=1, stdin_data=None, on_output=_sink
                )
        self.assertNotIn("_collect_streamed_output", env.__dict__)
        self.assertIsNotNone(proc.returncode)

    async def test_noop_for_unrelated_environment(self):
        class _OtherEnv:
            pass

        other = _OtherEnv()
        with _chunked_streamed_output(other):
            self.assertFalse(hasattr(other, "_collect_streamed_output"))

    async def test_magi_agent_run_streams_over_64kib_and_records_usage(self):
        """End-to-end MagiAgent.run wiring with a >150 KiB council.verdict line."""
        payload = "y" * 65500 + "한글" * 30000
        verdict_event = {
            "seq": 158,
            "type": "council.verdict",
            "ts": "2026-12-15T14:48:58Z",
            "data": {"round": 1, "member": "Melchior", "decision": "done", "thought": payload},
        }
        finished_event = {
            "seq": 198,
            "type": "turn.finished",
            "ts": "2026-12-15T15:47:17Z",
            "data": {"usage": {"in": 4321, "out": 654, "cached": 2100, "cacheReported": True}},
        }
        code = (
            "import sys; "
            f"sys.stdout.write({json.dumps(verdict_event, ensure_ascii=False)!r} + '\\n'); "
            f"sys.stdout.write({json.dumps(finished_event)!r} + '\\n'); "
            "sys.stderr.write('magi: tokens in 4321 / out 654\\n'); "
            "sys.stdout.flush(); sys.stderr.flush()"
        )

        class _StubDockerEnv(_DummyDockerEnv):
            def __init__(self):
                self._cb = None

            @contextlib.contextmanager
            def scoped_output_callback(self, cb):
                prev = self._cb
                self._cb = cb
                try:
                    yield
                finally:
                    self._cb = prev

            async def exec(self, command: str, env=None):
                proc = await _spawn_python(code)
                return await self._collect_streamed_output(
                    proc, timeout_sec=10, stdin_data=None, on_output=self._cb
                )

        with tempfile.TemporaryDirectory() as tmp:
            logs_dir = Path(tmp)
            agent = MagiAgent(logs_dir=logs_dir, model_name="qwen4:35b", binary_path=tmp)
            env = _StubDockerEnv()
            ctx = AgentContext()
            await agent.run("solve task", env, ctx)

            self.assertNotIn("_collect_streamed_output", env.__dict__)
            events = [
                json.loads(line)
                for line in (logs_dir / "magi-events.jsonl").read_text().splitlines()
                if line.strip()
            ]
            self.assertEqual([e["type"] for e in events], ["council.verdict", "turn.finished"])
            self.assertEqual(events[0]["data"]["thought"], payload)
            self.assertIn("magi: tokens in 4321 / out 654", (logs_dir / "magi-stdout.txt").read_text())
            self.assertEqual(ctx.n_input_tokens, 4321)
            self.assertEqual(ctx.n_output_tokens, 654)
            self.assertEqual(ctx.n_cache_tokens, 2100)


if __name__ == "__main__":
    unittest.main()
