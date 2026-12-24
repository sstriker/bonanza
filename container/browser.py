#!/usr/bin/env python3
"""Runs inside the container for "bonanza-dev browser".

Listens on 127.0.0.1:9982 and relays to bonanza_browser through an SSM
session. The session is opened when a page is requested and ended after
--idle minutes without traffic, so that leaving this running (or a tab
open) doesn't keep the core host from stopping itself. Never starts the
core host. Doesn't touch bonanza-up's tunnels.
"""
import argparse, asyncio, html, json, os, re, signal, socket, sys, time

PORT = 9982


def log(msg):
    print(time.strftime("%H:%M:%S"), msg, flush=True)


class Unavailable(Exception):
    pass


async def aws(*args):
    p = await asyncio.create_subprocess_exec(
        "aws", *args, stdin=asyncio.subprocess.DEVNULL,
        stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE)
    out, err = await p.communicate()
    if p.returncode:
        raise Unavailable(err.decode(errors="replace").strip() or "aws failed")
    return out.decode().strip()


class Tunnel:
    def __init__(self, stack, idle):
        self.stack, self.idle = stack, idle
        self.proc = self.port = self.session = None
        self.lock = asyncio.Lock()
        self.last = time.monotonic()
        self.clients = set()

    async def find(self):
        """Returns (instance, state, session document)."""
        try:
            await aws("sts", "get-caller-identity")
        except Unavailable:
            raise Unavailable("Not signed in to AWS. Run: bonanza-dev login")
        try:
            config = json.loads(await aws(
                "ssm", "get-parameter", "--name", f"/{self.stack}/config/stack",
                "--query", "Parameter.Value", "--output", "text"))
        except Unavailable as e:
            raise Unavailable(f"Can't read the settings of stack '{self.stack}'. Is it deployed? ({e})")
        found = (await aws(
            "ec2", "describe-instances", "--filters",
            f"Name=tag:bonanza-stack,Values={self.stack}", "Name=tag:bonanza-role,Values=core",
            "Name=instance-state-name,Values=pending,running,stopping,stopped",
            "--query", "Reservations[0].Instances[0].[InstanceId, State.Name]", "--output", "text")).split()
        if len(found) != 2 or found[0] == "None":
            raise Unavailable(f"Stack '{self.stack}' has no core host.")
        return found[0], found[1], config["portForwardDocument"]

    async def ensure(self):
        """Opens the session if there is none; returns its local port."""
        async with self.lock:
            self.last = time.monotonic()
            if self.proc and self.proc.returncode is None:
                return self.port
            await self._close("the session ended")
            iid, state, document = await self.find()
            if state != "running":
                raise Unavailable(f"The core host is {state}. Start it with bonanza-up or ops.sh start, then reload.")
            with socket.socket() as s:
                s.bind(("127.0.0.1", 0))
                port = s.getsockname()[1]
            self.proc = await asyncio.create_subprocess_exec(
                "aws", "ssm", "start-session", "--target", iid, "--document-name", document,
                "--parameters", f"portNumber={PORT},localPortNumber={port}",
                stdin=asyncio.subprocess.DEVNULL, stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.STDOUT, start_new_session=True)
            output, ready = [], asyncio.Event()

            async def read(proc):
                async for raw in proc.stdout:
                    line = raw.decode(errors="replace").strip()
                    output.append(line)
                    del output[:-20]
                    m = re.search(r"SessionId: (\S*-[0-9a-z]+)", line)
                    if m:
                        self.session = m.group(1)
                    if "Waiting for connections" in line:
                        ready.set()
                await proc.wait()
                ready.set()

            self.reader = asyncio.create_task(read(self.proc))
            try:
                await asyncio.wait_for(ready.wait(), 45)
            except asyncio.TimeoutError:
                pass
            if self.proc.returncode is not None or not ready.is_set():
                await self._close("it didn't open")
                raise Unavailable("The tunnel didn't open: " + " ".join(filter(None, output))[-500:])
            self.port, self.last = port, time.monotonic()
            log("tunnel open")
            return port

    async def _close(self, why):
        proc, session = self.proc, self.session
        self.proc = self.port = self.session = None
        for w in list(self.clients):
            w.close()
        if not proc:
            return
        # End the session on the AWS side first: that is what the core
        # host's idle check counts.
        if session:
            try:
                await asyncio.wait_for(aws("ssm", "terminate-session", "--session-id", session), 20)
            except (Unavailable, asyncio.TimeoutError) as e:
                log(f"couldn't confirm the end of session {session}: {e}")
        try:
            os.killpg(proc.pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        try:
            await asyncio.wait_for(proc.wait(), 5)
        except asyncio.TimeoutError:
            os.killpg(proc.pid, signal.SIGKILL)
        log(f"tunnel closed: {why}")

    async def close(self, why):
        async with self.lock:
            await self._close(why)

    async def watch(self):
        while True:
            await asyncio.sleep(min(15, self.idle / 4))
            async with self.lock:
                if self.proc and time.monotonic() - self.last > self.idle:
                    await self._close(f"no traffic for {self.idle / 60:g} minutes; it reopens when you load a page")

    async def serve(self, reader, writer):
        up = None
        try:
            # Wait for a request: browsers also open connections they
            # never use, and those shouldn't open a session.
            first = await reader.read(65536)
            if not first:
                return
            try:
                port = await self.ensure()
                upstream, up = await asyncio.open_connection("127.0.0.1", port)
            except (Unavailable, OSError) as e:
                log(str(e))
                body = f"<h1>bonanza_browser isn't available</h1><p>{html.escape(str(e))}</p>".encode()
                writer.write(b"HTTP/1.1 503 Service Unavailable\r\nContent-Type: text/html; charset=utf-8\r\n"
                             b"Connection: close\r\nContent-Length: %d\r\n\r\n" % len(body) + body)
                await writer.drain()
                return
            self.clients |= {writer, up}

            async def copy(src, dst, data=b""):
                while True:
                    if data:
                        self.last = time.monotonic()
                        dst.write(data)
                        await dst.drain()
                    data = await src.read(65536)
                    if not data:
                        return

            tasks = [asyncio.create_task(copy(reader, up, first)), asyncio.create_task(copy(upstream, writer))]
            await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
            for t in tasks:
                t.cancel()
            await asyncio.gather(*tasks, return_exceptions=True)
        except OSError:
            pass
        finally:
            for w in (writer, up):
                if w:
                    self.clients.discard(w)
                    w.close()


async def main():
    ap = argparse.ArgumentParser(prog="bonanza-dev browser")
    ap.add_argument("--stack", default="bonanza")
    ap.add_argument("--idle", type=float, default=10, metavar="MINUTES", help="close the tunnel after this long without traffic (default 10)")
    ap.add_argument("--test", action="store_true", help="serve a dummy page instead")
    a = ap.parse_args()
    if a.idle <= 0:
        ap.error("--idle must be more than 0")
    os.environ.setdefault("AWS_PROFILE", "bonanza-admin")
    t = Tunnel(a.stack, a.idle * 60)

    async def dummy(reader, writer):
        await reader.read(65536)
        body = b"<h1>bonanza-dev browser test: this works</h1>\n"
        writer.write(b"HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nConnection: close\r\nContent-Length: %d\r\n\r\n" % len(body) + body)
        await writer.drain()
        writer.close()

    if not a.test:
        try:
            _, state, _ = await t.find()
        except Unavailable as e:
            sys.exit(f"browser: {e}")
    try:
        await asyncio.start_server(dummy if a.test else t.serve, "127.0.0.1", PORT)
    except OSError:
        sys.exit(f"browser: port {PORT} is already in use")
    log(f"http://localhost:{PORT} is ready (Ctrl+C to stop)")
    if not a.test:
        log(f"stack {a.stack}, core host {state}; the tunnel opens when you load a page and closes after {a.idle:g} idle minutes")
        watcher = asyncio.create_task(t.watch())
    stop = asyncio.Event()
    for s in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        asyncio.get_running_loop().add_signal_handler(s, stop.set)
    await stop.wait()
    await t.close("stopped")


asyncio.run(main())
