#!/usr/bin/env bats
# The push step's http.extraheader reset, against a local HTTP listener.
#
# actions/checkout persists the job-start token as an extraheader in the local
# git config. The push step must send exactly ONE Authorization header (the
# fresh token): `-c <key>=` resets the multi-valued list before adding it.

setup() {
  load common
  HDRS="$BATS_TEST_TMPDIR/headers"; PORT_FILE="$BATS_TEST_TMPDIR/port"
  # Records the Authorization headers of each request, answers 404. Times out
  # so a request git never sends cannot hang the job.
  python3 - "$PORT_FILE" "$HDRS" <<'EOF' &
import http.server, sys
port_file, hdr_file = sys.argv[1], sys.argv[2]
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        auth = self.headers.get_all("Authorization") or []
        with open(hdr_file, "a") as f:
            f.write("%d %s\n" % (len(auth), " | ".join(auth)))
        self.send_response(404); self.end_headers()
    def log_message(self, *a): pass
s = http.server.HTTPServer(("127.0.0.1", 0), H)
s.timeout = 10
open(port_file, "w").write(str(s.server_address[1]))
s.handle_request()
EOF
  SERVER=$!
  for _ in $(seq 1 50); do [ -s "$PORT_FILE" ] && break; sleep 0.1; done
  URL="http://127.0.0.1:$(cat "$PORT_FILE")/"
  REPO="$BATS_TEST_TMPDIR/repo"
  git init -q "$REPO"
  git -C "$REPO" config "http.$URL.extraheader" "AUTHORIZATION: basic STALE"
}

teardown() { kill "$SERVER" 2>/dev/null || true; }

# ls_remote [-c ...]: one request through the given config overrides.
ls_remote() {
  git -C "$REPO" "$@" ls-remote "${URL}r.git" >/dev/null 2>&1 || true
  wait "$SERVER" 2>/dev/null || true
}

@test "with the reset: one Authorization header, the fresh one" {
  ls_remote -c "http.$URL.extraheader=" -c "http.$URL.extraheader=AUTHORIZATION: basic FRESH"
  assert_equal "$(cat "$HDRS")" "1 basic FRESH"
}

@test "control, without the reset: the stale header goes out too" {
  ls_remote -c "http.$URL.extraheader=AUTHORIZATION: basic FRESH"
  assert_equal "$(cat "$HDRS")" "2 basic STALE | basic FRESH"
}
