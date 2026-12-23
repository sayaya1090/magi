import unittest

from bench.harbor.council_audit import assessment, observations


class AuditTest(unittest.TestCase):
    def test_only_following_actual_calls_in_this_turn(self):
        def row(phase, **extra):
            return dict(session="s", reviewThrough=9, phase=phase, **extra)

        def event(seq, kind, **data):
            return dict(sessionId="s", seq=seq, type=kind, data=data)

        audit = [row("review", advice="check", reviewMs=1200, time="2026-01-01T00:00:00Z"),
                 row("request", additionalToolStarts=1, time="2026-01-01T00:00:02Z"), row("request"),
                 row("response", messageId="m", proposedTools=["write"])]
        events = [event(3, "tool.started", tool="prior"), event(4, "turn.finished"),
                  event(8, "tool.started", tool="check"), event(10, "tool.started", tool="earlier"),
                  event(11, "part.appended", messageId="m"),
                  event(12, "tool.started", tool="read"),
                  event(13, "council.decided", decision="done"),
                  event(14, "turn.finished"), event(15, "tool.started", tool="later")]
        item, = observations(audit, events)
        self.assertEqual(item["attempts"], 2)
        self.assertEqual(item["additionalToolStarts"], 1)
        self.assertEqual(item["queueMs"], 2000)
        self.assertEqual(item["deliveryMs"], 3200)
        self.assertEqual(item["before"], [{"seq": 8, "tool": "check"}])
        self.assertEqual(item["intervening"], [{"seq": 10, "tool": "earlier"}])
        self.assertTrue(item["responseSeen"])
        self.assertEqual(item["following"], [{"seq": 12, "tool": "read"}])
        self.assertEqual(item["decisions"], ["done"])
        lost, = observations([audit[0], row("discard", status="closed")], events)
        self.assertEqual(lost["discard"], "closed")
        self.assertFalse(lost["following"])

    def test_outcome_does_not_infer_adoption(self):
        record = dict(trial="a", session="s", reviewThrough=2, score=1)
        self.assertIsNone(assessment(record, {})["assessment"]["changedApproach"])
        labels = {"a/s/2": {"alreadyResolved": True, "changedApproach": False}}
        item = assessment(record, labels)
        self.assertTrue(item["assessment"]["alreadyResolved"])
        self.assertFalse(item["assessment"]["changedApproach"])
        with self.assertRaises(ValueError):
            assessment(record, {"a/s/2": {"extraWork": "unknown"}})
