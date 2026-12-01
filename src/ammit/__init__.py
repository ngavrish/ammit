"""Report what a long-running pipeline is doing, so something outside it can judge.

The client half of ammit. No dependencies, and it never blocks the work it
reports on: every send is best-effort and off the caller's thread, so a server
that is down costs the pipeline milliseconds and nothing else. A watchdog that
can take the pipeline with it is not a watchdog.

    import ammit

    run = ammit.Run("APF-1934", tags={"mode": "test"})
    with run.phase("implementing"):
        with run.session("implement", branch="req-3", model="sonnet") as s:
            s.turn()                       # heartbeat: this one is still thinking
            s.spend(usd=0.42, tokens_in=120_000, tokens_out=3_400)
    run.finish("PASS", "31 scenarios, 0 failures")

Every call is a fact with a timestamp. What the facts mean — too long, too
expensive, too quiet — is the server's business, and the limits live in its
config rather than in the code that reports.
"""

from __future__ import annotations

import json
import os
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from collections.abc import Mapping
    from typing import Self

__version__ = "0.1.0"
__all__ = ["HttpRequest", "Phase", "Run", "Session", "endpoint", "fetch", "send"]

_endpoint_url = [os.getenv("AMMIT_URL", "http://ammit:8099")]
_TIMEOUT = float(os.getenv("AMMIT_TIMEOUT", "3"))
# How often a client that cannot reach ammit says so. Every failure would
# drown the run's own output; never would hide that nothing is being recorded.
_COMPLAIN_EVERY_S = 60
_ENABLED = os.getenv("AMMIT_DISABLE", "0") != "1"
_last_complaint = [0.0]


def endpoint(url: str = "") -> str:
    """Where events go. Set once here, or through AMMIT_URL."""
    if url:
        _endpoint_url[0] = url.rstrip("/")
    return _endpoint_url[0]


_OPENER = urllib.request.build_opener()


class HttpRequest(urllib.request.Request):
    """A request whose URL is http or https. Anything else, file: and ftp: among
    them, is refused before it is built."""

    def __init__(self, url: str, payload: bytes | None = None,
                 headers: Mapping[str, str] | None = None, method: str | None = None) -> None:
        scheme = urllib.parse.urlsplit(url).scheme
        if scheme not in ("http", "https"):
            raise ValueError(f"ammit: {url!r} is not an http(s) URL")
        super().__init__(url, payload, dict(headers or {}), method=method)


def fetch(request: HttpRequest, timeout: float) -> bytes:
    """The body the server answered with."""
    with _OPENER.open(request, timeout=timeout) as response:
        answer: bytes = response.read()
    return answer


def send(kind: str, **fields: object) -> None:
    """One event, best-effort, off the caller's thread.

    Reporting must never be the reason a run is slower or stops. If the server is
    unreachable the event is dropped and a line is printed once a minute rather
    than once an event.
    """
    if not _ENABLED:
        return
    event_json = json.dumps({"kind": kind, "at": time.time(), **fields}).encode()
    threading.Thread(target=_post, args=(event_json,), daemon=True).start()


def _post(event_json: bytes) -> None:
    req = HttpRequest(f"{_endpoint_url[0]}/events", payload=event_json,
                                 headers={"Content-Type": "application/json"},
                                 method="POST")
    try:
        fetch(req, _TIMEOUT)
    except (urllib.error.URLError, OSError, ValueError) as exc:
        now = time.time()
        if now - _last_complaint[0] > _COMPLAIN_EVERY_S:
            _last_complaint[0] = now
            print(f"ammit: not reporting ({exc})", flush=True)


class Session:
    """One conversation with a model, or one long tool call.

    `turn()` is the heartbeat the server watches. A session that stops calling it
    is waiting on something that is not coming back — two hours inside a single
    turn, no error, no retry, is the failure this project was written for.
    """

    def __init__(self, run: Run, agent: str, branch: str = "", model: str = ""):
        self.run, self.agent, self.branch, self.model = run, agent, branch, model
        self.id = uuid.uuid4().hex[:12]
        self.turns = 0
        self.usd = 0.0
        self._t0 = time.time()

    def __enter__(self) -> Self:
        send("session_start", run=self.run.id, session=self.id, agent=self.agent,
             branch=self.branch, model=self.model, phase=self.run.current_phase)
        return self

    def __exit__(self, exc_type: object, exc: object, traceback: object) -> None:
        send("session_end", run=self.run.id, session=self.id, agent=self.agent,
             seconds=round(time.time() - self._t0, 1), turns=self.turns,
             usd=round(self.usd, 4), failed=bool(exc_type),
             error=str(exc)[:300] if exc else "")

    def turn(self, note: str = "") -> None:
        self.turns += 1
        send("turn", run=self.run.id, session=self.id, agent=self.agent,
             branch=self.branch, phase=self.run.current_phase, n=self.turns,
             note=note[:400])

    def spend(self, usd: float = 0.0, tokens_in: int = 0, tokens_out: int = 0,
              cache_read: int = 0, cache_write: int = 0) -> None:
        self.usd += usd
        send("spend", run=self.run.id, session=self.id, agent=self.agent,
             phase=self.run.current_phase, usd=usd, tokens_in=tokens_in,
             tokens_out=tokens_out, cache_read=cache_read, cache_write=cache_write)

    def log(self, log_line: str, level: str = "text") -> None:
        """A line of what the session actually did.

        Optional, and worth it: the difference between "this took two hours" and
        "this took two hours and here is the last thing it said" is the whole
        diagnosis.
        """
        send("log", run=self.run.id, session=self.id, agent=self.agent,
             branch=self.branch, phase=self.run.current_phase, level=level,
             text=log_line[:8000])


class Phase:
    def __init__(self, run: Run, phase_name: str):
        self.run, self.name = run, phase_name
        self._t0 = time.time()

    def __enter__(self) -> Self:
        self.run.current_phase = self.name
        send("phase_start", run=self.run.id, phase=self.name)
        return self

    def __exit__(self, exc_type: object, exc: object, traceback: object) -> None:
        send("phase_end", run=self.run.id, phase=self.name,
             seconds=round(time.time() - self._t0, 1), failed=bool(exc_type))
        self.run.current_phase = ""


class Run:
    """One unit of work the outside world cares about — a ticket, a job, a build."""

    def __init__(self, run_name: str, run_id: str = "", tags: dict[str, str] | None = None,
                 url: str = ""):
        if url:
            endpoint(url)
        self.id = run_id or uuid.uuid4().hex[:12]
        self.name = run_name
        self.current_phase = ""
        self._t0 = time.time()
        send("run_start", run=self.id, name=run_name, tags=tags or {})

    @property
    def started_at(self) -> float:
        return self._t0

    def phase(self, phase_name: str) -> Phase:
        return Phase(self, phase_name)

    def session(self, agent: str, branch: str = "", model: str = "") -> Session:
        return Session(self, agent, branch, model)

    def document(self, kind: str, document_text: str, phase: str = "") -> None:
        """An artefact a phase produced: a map of the codebase, the requirements,
        a report.

        The body is written to a file and the row keeps the path — a framework
        map is over a megabyte, and a database that swallows one per run is a
        database nobody wants to keep for a year. Sent synchronously, because a
        document is worth the wait a turn is not."""
        payload = json.dumps({"run": self.id, "kind": kind, "phase": phase,
                              "body": document_text}).encode()
        req = HttpRequest(f"{_endpoint_url[0]}/documents", payload=payload,
                                     headers={"Content-Type": "application/json"},
                                     method="POST")
        try:
            fetch(req, max(_TIMEOUT, 30))
        except (urllib.error.URLError, OSError) as exc:
            print(f"ammit: document {kind} not stored ({exc})", flush=True)

    def note(self, note_text: str, **fields: object) -> None:
        send("note", run=self.id, text=note_text[:2000], **fields)

    def finish(self, verdict: str = "", summary: str = "") -> None:
        send("run_end", run=self.id, verdict=verdict, summary=summary[:2000],
             seconds=round(time.time() - self._t0, 1))

    def __enter__(self) -> Self:
        return self

    def __exit__(self, exc_type: object, exc: object, traceback: object) -> None:
        self.finish("FAILED" if exc_type else "", str(exc)[:300] if exc else "")
