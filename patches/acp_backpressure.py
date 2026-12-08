"""Patch FreeHand's ACP output queue to wait for the writer instead of disconnecting at once.

session/load replays the whole conversation synchronously. Upstream's put_nowait on a 128-frame
queue drops the connection as soon as the replay outruns the writer thread, so any conversation
with more than about 60 tool calls can never be continued. Waiting up to 5 seconds keeps upstream's
protection against a client that stops reading: its writer gives up after the same 5 seconds.

Usage: python acp_backpressure.py <path to freehand/acp.py>
"""
import sys
from pathlib import Path

OLD = "self.queue.put_nowait((json.dumps(msg, ensure_ascii=False) + \"\\n\").encode(\"utf-8\"))"
NEW = "self.queue.put((json.dumps(msg, ensure_ascii=False) + \"\\n\").encode(\"utf-8\"), timeout=5)"

path = Path(sys.argv[1])
source = path.read_text(encoding="utf-8")
if source.count(OLD) != 1:
    sys.exit(f"{path}: expected exactly one Stdio.send put_nowait; FreeHand changed, review the patch")
path.write_text(source.replace(OLD, NEW), encoding="utf-8")
print(f"patched {path}")
