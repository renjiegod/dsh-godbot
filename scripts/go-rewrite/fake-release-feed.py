"""Serve packaged Godbot versions the way the GitHub Releases API does, for smoke tests.

    python3 -I fake-release-feed.py PORT [--bootstrap BOOTSTRAP_DIR] DIST_DIR [DIST_DIR ...]

Each DIST_DIR is the output of package-host.sh for one version. Download URLs use the
Host header of the request, so a container reaching the host by another name gets
links it can follow. Paths under /bad/ serve the same releases with a SHA256SUMS.sig
from another key. BOOTSTRAP_DIR contains helpers built for the fixture publisher.
"""
import argparse
import base64
import json
import os
import pathlib
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

REPO = "renjiegod/godbot"
parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("port", type=int)
parser.add_argument("--bootstrap", type=pathlib.Path)
parser.add_argument("dists", nargs="+", type=pathlib.Path)
args = parser.parse_intermixed_args()
port = args.port
dists = [d.resolve() for d in args.dists]
versions = {}
for dist in dists:
    names = sorted(p.name for p in dist.iterdir() if p.is_file())
    found = [re.match(r"godbot-(.+)-(darwin|linux)-(arm64|amd64)\.tar\.gz$", n) for n in names]
    version = next(m.group(1) for m in found if m)
    versions[version] = (dist, names)
bad_signature = base64.b64encode(os.urandom(64)).decode() + "\n"


def release(base, version, bad):
    dist, names = versions[version]
    prefix = f"{base}/bad" if bad else base
    return {
        "tag_name": "v" + version,
        "draft": False,
        "prerelease": "-" in version,
        "assets": [
            {"name": n, "browser_download_url": f"{prefix}/dl/v{version}/{n}", "size": (dist / n).stat().st_size}
            for n in names
        ],
    }


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?", 1)[0]
        bad = path.startswith("/bad/")
        if bad:
            path = path[4:]
        bootstrap = re.fullmatch(r"/bootstrap/(godbot-install-(darwin|linux)-(arm64|amd64))", path)
        if bootstrap and args.bootstrap:
            asset = args.bootstrap / bootstrap.group(1)
            if asset.is_file():
                return self.send(asset.read_bytes(), "application/octet-stream")
        base = "http://" + self.headers.get("Host", f"127.0.0.1:{port}")
        api = f"/repos/{REPO}/releases"
        ordered = sorted(versions, reverse=True)
        if path == api:
            return self.send(json.dumps([release(base, v, bad) for v in ordered]).encode(), "application/json")
        if path == api + "/latest":
            stable = [v for v in ordered if "-" not in v]
            if not stable:
                return self.send(b'{"message":"Not Found"}', "application/json", 404)
            return self.send(json.dumps(release(base, stable[0], bad)).encode(), "application/json")
        m = re.match(rf"^{re.escape(api)}/tags/v(.+)$", path)
        if m and m.group(1) in versions:
            return self.send(json.dumps(release(base, m.group(1), bad)).encode(), "application/json")
        m = re.match(r"^/dl/v([^/]+)/([^/]+)$", path)
        if m and m.group(1) in versions and m.group(2) in versions[m.group(1)][1]:
            if bad and m.group(2) == "SHA256SUMS.sig":
                return self.send(bad_signature.encode(), "application/octet-stream")
            return self.send((versions[m.group(1)][0] / m.group(2)).read_bytes(), "application/octet-stream")
        self.send(b'{"message":"Not Found"}', "application/json", 404)

    def send(self, body, kind, status=200):
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()
