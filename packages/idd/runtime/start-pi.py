"""Run Pi under the caller's timeout and acknowledge only a successful exec."""

import os
import signal
import subprocess
import sys

# GNU timeout signals the whole process group. Stay alive on TERM so timeout
# still escalates to KILL if Pi ignores TERM. A caught handler resets on exec.
signal.signal(signal.SIGTERM, lambda *_: None)
try:
    os.set_inheritable(3, False)
except OSError:
    pass

try:
    child = subprocess.Popen([os.path.abspath(sys.argv[1]), *sys.argv[2:]], close_fds=False)
except OSError as exc:
    try:
        os.write(3, b"not-started\n")
    except OSError:
        pass
    print(f"issue-dev: could not start Pi: {exc.strerror}", file=sys.stderr)
    sys.exit(127 if isinstance(exc, FileNotFoundError) else 126)

# The notification pipe is not Pi's stdout and is not inherited by Pi.
# Keep it open until Pi exits so the observer can stop retrying on EOF.
# Notification failure must not change the child's exit status.
try:
    os.write(3, b"started\n")
except OSError:
    pass

status = child.wait()
if status < 0:
    sys.exit(128 - status)
sys.exit(status)
