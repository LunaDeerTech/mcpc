"""Stream a CI command and publish short Go test diagnostics to the job checks."""

from collections import deque
import re
import subprocess
import sys

sys.stdout.reconfigure(encoding="utf-8", errors="replace")


def annotate(level, line):
    print(f"::{level}::{line.replace('%', '%25')}", flush=True)


process = subprocess.Popen(sys.argv[1:], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
diagnostics = deque(maxlen=12)
for raw in process.stdout:
    line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
    print(line, flush=True)
    if "registered tools exercised;" in line or "unavailable on this runner:" in line:
        annotate("notice", line.strip()[:900])
    elif re.search(r"(?:^\s*--- (?:PASS|SKIP): Test(?:MacOSInstaller|WindowsInstaller|ComputerMCP)|^\s*--- FAIL:|_test\.go:\d+:|^panic:|^fatal error:|\.go:\d+:\d+:)", line):
        if "--- PASS:" in line:
            annotate("notice", line.strip()[:400])
        else:
            diagnostics.append(line.strip()[:900])
    elif diagnostics and (line.startswith("        ") or line.startswith("    + ")):
        # Multiline installer output can contain the underlying OS error.
        diagnostics.append(line.strip()[:900])

code = process.wait()
if code:
    for line in diagnostics:
        annotate("error", line)
sys.exit(code)
