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

report_exit = sys.argv[1] == "--report-exit"
argv = sys.argv[2:] if report_exit else sys.argv[1:]
try:
    child = subprocess.Popen([os.path.abspath(argv[0]), *argv[1:]], close_fds=False)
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
if report_exit:
    # Report the child's wait result, not GNU timeout's numeric status.
    # An ordinary exit(143), for instance, is not proof of a signal.
    try:
        os.write(3, b"signaled\n" if status < 0 else f"exited {status}\n".encode("ascii"))
    except OSError:
        pass
if status < 0:
    sys.exit(128 - status)
sys.exit(status)
