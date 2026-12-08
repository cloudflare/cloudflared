METRICS_PORT = 51000
MAX_RETRIES = 5
BACKOFF_SECS = 7
DNS_BACKOFF_SECS = 15
MAX_LOG_LINES = 50

MANAGEMENT_HOST_NAME = "management.argotunnel.com"

# How long to wait for the cloudflared process to exit after SIGTERM before
# sending SIGKILL.
GRACEFUL_SHUTDOWN_TIMEOUT = 10
# How long to wait for each pipe reader thread to finish after the process
# exits.
READER_THREAD_JOIN_TIMEOUT = 5
# How long to wait for an expected log message to appear before giving up.
LOG_POLL_TIMEOUT = 30
# How often to re-check the accumulated log lines while polling.
LOG_POLL_INTERVAL = 0.5
# How long to wait for cloudflared to report no ready connections, or to exit,
# after it receives a termination signal.
SHUTDOWN_POLL_TIMEOUT = 10
# How often to poll the readiness endpoint while waiting for shutdown. This is
# kept short so termination tests measure how long cloudflared takes to shut
# down rather than the polling interval.
SHUTDOWN_POLL_INTERVAL = 0.1
# Timeout in seconds for each readiness request during shutdown polling.
SHUTDOWN_POLL_REQUEST_TIMEOUT = 1

# Quick tunnel creation is rate limited (HTTP 429) when too many quick tunnels
# are being created, so it is retried with an exponential back-off.
QUICKTUNNEL_CREATE_MAX_ATTEMPTS = 5
QUICKTUNNEL_CREATE_BACKOFF_SECS = 10
QUICKTUNNEL_CREATE_MAX_BACKOFF_SECS = 60
# A new quick tunnel hostname can take up to 2 minutes to become available, and
# the NXDOMAIN answers received before that are cached for up to 60 seconds
# (the negative TTL of trycloudflare.com).
QUICKTUNNEL_READY_TIMEOUT_SECS = 240


def protocols():
    return ["http2", "quic"]
