"""Join private interim observations to a completed Harbor trial, offline."""
import argparse
import json
from datetime import datetime
from collections import defaultdict
from pathlib import Path


def rows(path):
    with path.open() as stream:
        for line in stream:
            yield json.loads(line)


def observations(audit, events):
    """Trace actual calls after the response, without inferring adoption."""
    groups = defaultdict(list)
    for row in audit:
        groups[row["session"], row["reviewThrough"]].append(row)
    for (sid, seq), group in groups.items():
        review = next((r for r in group if r["phase"] == "review"), None)
        if not review or not review.get("advice"):
            continue
        response = next((r for r in group if r["phase"] == "response"), {})
        message = response.get("messageId")
        record = dict(review, attempts=sum(r["phase"] == "request" for r in group),
                      discard=next((r["status"] for r in group if r["phase"] == "discard"), None),
                      messageId=message, following=[], decisions=[])
        request = next((r for r in group if r["phase"] == "request"), None)
        if request and "additionalToolStarts" in request:
            record["additionalToolStarts"] = request["additionalToolStarts"]
            delay = datetime.fromisoformat(request["time"]) - datetime.fromisoformat(review["time"])
            record["queueMs"] = round(delay.total_seconds() * 1000)
            record["deliveryMs"] = review.get("reviewMs", 0) + record["queueMs"]
        # Preserve the timeline for human review. Tool names alone cannot
        # establish whether a finding was true, acted on or useful.
        record.update(before=[], intervening=[], responseSeen=False)
        started = False
        for e in events:
            if e["sessionId"] != sid:
                continue
            if e["seq"] <= seq:
                if e["type"] == "turn.finished":
                    record["before"].clear()
                elif e["type"] == "tool.started":
                    record["before"].append({"seq": e["seq"], "tool": e["data"]["tool"]})
                    record["before"] = record["before"][-6:]
                continue
            if not message and e["type"] == "tool.started":
                continue
            kind, data = e["type"], e["data"]
            if kind == "turn.finished":
                record["finishReason"] = data.get("reason")
                record["unverified"] = data.get("unverified", False)
                break
            if kind == "council.decided":
                record["decisions"].append(data.get("decision"))
            if message and kind == "part.appended" and data.get("messageId") == message:
                started = True
                record["responseSeen"] = True
            if not started and kind == "tool.started":
                record["intervening"].append({"seq": e["seq"], "tool": data["tool"]})
            if started and kind == "tool.started" and len(record["following"]) < 6:
                record["following"].append({"seq": e["seq"], "tool": data["tool"]})
        yield record


def trial_records(trial):
    result = json.loads((trial / "result.json").read_text())
    score = ((result.get("verifier_result") or {}).get("rewards") or {}).get("reward")
    ctrf = trial / "verifier/ctrf.json"
    failed = None
    if ctrf.is_file():
        tests = json.loads(ctrf.read_text())["results"]["tests"]
        failed = [check["name"] for check in tests if check["status"] == "failed"]
    root = trial / "artifacts/logs/artifacts/magi"
    for audit in sorted((root / "council-audit").glob("*.jsonl")):
        journal = next((root / "projects").glob("*/" + audit.name))
        for record in observations(rows(audit), list(rows(journal))):
            yield dict(record, trial=trial.name, score=score, failedChecks=failed)


def assessment(record, labels):
    """Join optional reviewer labels without feeding them to either model."""
    key = f"{record['trial']}/{record['session']}/{record['reviewThrough']}"
    fields = ("alreadyResolved", "predictedFailure", "changedApproach", "extraWork")
    notes = labels.get(key, {})
    if any(notes.get(k) is not None and type(notes[k]) is not bool for k in fields):
        raise ValueError(f"Expected true, false or null for {key}")
    return dict(record, assessmentId=key, assessment={k: notes.get(k) for k in fields},
                rationale=notes.get("rationale"))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("trials", nargs="+", type=Path)
    parser.add_argument("--labels", type=Path, help="Optional private JSON keyed by assessmentId")
    args = parser.parse_args()
    labels = json.loads(args.labels.read_text()) if args.labels else {}
    for trial_dir in args.trials:
        for observation in trial_records(trial_dir):
            print(json.dumps(assessment(observation, labels), ensure_ascii=False))
