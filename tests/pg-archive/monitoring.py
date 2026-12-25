"""Exercise sql_exporter queries against isolated archive and live runs."""
import os
from pathlib import Path
import re
import subprocess
import sys

TEMPLATES = Path(__file__).resolve().parents[2] / "monitoring/ansible/roles/exporter_common/templates"


def query(collector, name):
    template = (TEMPLATES / f"{collector}.collector.yml.j2").read_text()
    body = template.split(f"query_name: {name}\n")[1].split("query: |")[1].split(";")[0]
    default = (TEMPLATES.parents[1] / "sql_exporter/defaults/main.yml").read_text()
    lease = re.search(r"classifier_stale_claim_seconds: (\d+)", default).group(1)
    return body.replace("{{ classifier_stale_claim_seconds }}", lease)


def sql(statement):
    return subprocess.check_output(["psql", "-XAtq", "-v", "ON_ERROR_STOP=1"], input=statement, text=True).splitlines()


def check_progress(head, finalized):
    state = query("ton_indexer_common", "ton_indexer_common_state")
    rows = sql(f"SELECT last_masterchain_seqno, finalized_masterchain_seqno FROM ({state}) AS progress;")
    assert rows == [f"{head}|{finalized}"], rows


def check_queue(first):
    queue = query("ton_classifier_queue", "ton_classifier_queue_state")
    failures = query("ton_classifier_queue", "ton_classifier_failures_state")
    middle, last = first + 1, first + 2
    # Use the three real repair tasks. A single transaction fixes now() at
    # the lease boundary (256 seqnos x 10 s) and restores them for replay.
    lines = sql(f"""
    BEGIN;
    {queue};
    UPDATE _classifier_tasks SET claimed_at=now() WHERE mc_seqno={first};
    UPDATE _classifier_tasks SET start_after=now() WHERE mc_seqno={middle};
    UPDATE _classifier_tasks SET start_after=now() + interval '1 hour' WHERE mc_seqno={last};
    {queue};
    UPDATE _classifier_tasks SET claimed_at=now() - interval '2560 seconds' WHERE mc_seqno={middle};
    INSERT INTO _classifier_tasks(trace_id) VALUES (repeat('b',64)::tonhash);
    {queue};
    UPDATE _classifier_tasks SET claimed_at=now() - interval '2561 seconds' WHERE mc_seqno={first};
    INSERT INTO _classifier_tasks(trace_id,trace_sort_seqno) VALUES (repeat('a',64)::tonhash,{last+1});
    {queue};
    {failures};
    ROLLBACK;
    """)
    # total, eligible, deferred, claimed, stale, unclaimed bounds, eligible bounds
    assert lines[:-1] == [
        f"3|3|0|0|0|{first}|{last}|{first}|{last}",
        f"3|1|1|1|0|{middle}|{last}|{middle}|{middle}",
        f"4|1|1|2|0|{last}|{last}|-1|-1",
        f"5|3|1|1|1|{last}|{last+1}|{first}|{last+1}",
    ], lines
    total, broken, retryable = map(int, lines[-1].split("|"))
    assert total == broken + retryable, lines
    print("classifier task queue and failure counts OK")


if __name__ == "__main__":
    check_progress(int(os.environ["B"]), -1)
    check_queue(int(sys.argv[1]))
