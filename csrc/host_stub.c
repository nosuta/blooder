// Native stubs for the web host imports declared by the JsHost
// extern service in web/js_host.blood (Phase 5).
//
// On wasm32 this file is empty: the host_* symbols stay undefined at
// link time (--allow-undefined via wasmwrap/wasm-ld) and are
// satisfied by the JS host's import object (web/worker.js).
// Natively the stubs record every posted frame into a log buffer
// ("post <port> <hex>\n") so the web shell tests can assert exactly
// what the shell posted, stamped envelopes included
// (blooder_host_stub_reset / blooder_host_stub_log are the test
// hooks, declared by an extern service in web/web_shell.blood).
#ifndef __wasm32__

#include <stddef.h>
#include <stdint.h>
#include <string.h>

static char log_buf[262144];
static size_t log_len = 0;
static int64_t stub_now_ms = 0;

static void log_frame(int64_t port, const uint8_t *data, size_t len) {
    static const char hexd[] = "0123456789abcdef";
    char hdr[32];
    size_t hlen = 0;
    uint64_t p = (uint64_t)port;
    // "post " + decimal port + " "
    const char *pre = "post ";
    while (*pre && log_len < sizeof(log_buf) - 64) {
        log_buf[log_len++] = *pre++;
    }
    char digits[24];
    size_t nd = 0;
    if (p == 0) {
        digits[nd++] = '0';
    }
    while (p > 0) {
        digits[nd++] = (char)('0' + (p % 10));
        p /= 10;
    }
    if (port < 0) {
        log_buf[log_len++] = '-';
    }
    while (nd > 0 && log_len < sizeof(log_buf) - 64) {
        log_buf[log_len++] = digits[--nd];
    }
    (void)hdr;
    (void)hlen;
    if (log_len < sizeof(log_buf) - 64) {
        log_buf[log_len++] = ' ';
    }
    for (size_t i = 0; i < len && log_len + 2 < sizeof(log_buf) - 64; i++) {
        log_buf[log_len++] = hexd[data[i] >> 4];
        log_buf[log_len++] = hexd[data[i] & 15];
    }
    if (log_len < sizeof(log_buf) - 64) {
        log_buf[log_len++] = '\n';
    }
    log_buf[log_len] = '\0';
}

int32_t blooder_host_stub_reset(void) {
    log_len = 0;
    log_buf[0] = '\0';
    return 0;
}

int64_t blooder_host_stub_log(char *out, size_t cap) {
    size_t n = log_len < cap ? log_len : cap;
    memcpy(out, log_buf, n);
    return (int64_t)n;
}

void blooder_host_stub_set_now(int64_t ms) {
    stub_now_ms = ms;
}

int32_t host_post(int64_t port, const uint8_t *data, size_t len) {
    log_frame(port, data, len);
    return 0;
}

// Weak: nostr-blood's host_stub.c defines host_now_ms too (same
// JsHost contract name); when both C shims link into one app
// binary the strong definition wins and this weak fallback
// covers blooder-only links.
__attribute__((weak)) uint64_t host_now_ms(void) {
    return (uint64_t)stub_now_ms;
}

// JS SQLite host (web/worker.js createJsDb): natively there is
// no JS database, so requests fail (the Blood JsDb layer maps
// -1 to sql.Error) and host_is_web reports the native side of
// the AppStoreLive branch. Requests are logged like posts so
// tests can assert the JSON protocol shape.
int64_t host_db_request(int32_t db, const uint8_t *req, size_t req_len,
                        uint8_t *out, size_t out_cap) {
    (void)out;
    (void)out_cap;
    log_frame((int64_t)db, req, req_len);
    return -1;
}

int32_t host_is_web(void) {
    return 0;
}

// No session KV natively (see web/worker.js hostState): gets
// always miss and sets are discarded. Web-only discovery
// paths (engine portable state) treat a miss as "create".
int64_t host_state_get(const uint8_t *key, size_t key_len, uint8_t *out,
                       size_t out_cap) {
    (void)key;
    (void)key_len;
    (void)out;
    (void)out_cap;
    return -1;
}

int32_t host_state_set(const uint8_t *key, size_t key_len,
                       const uint8_t *value, size_t value_len) {
    (void)key;
    (void)key_len;
    (void)value;
    (void)value_len;
    return 0;
}

// No page shim exists natively: reverse waits always time out
// (web reverse_call on native test stacks maps this to the
// usual "reverse call failed" error path).
int64_t host_reverse_wait(int64_t id, const uint8_t *type, size_t type_len,
                          const uint8_t *payload, size_t payload_len,
                          uint8_t *out, size_t out_cap,
                          int64_t timeout_ms) {
    (void)id;
    (void)type;
    (void)type_len;
    (void)payload;
    (void)payload_len;
    (void)out;
    (void)out_cap;
    (void)timeout_ms;
    return -1;
}

#endif /* __wasm32__ */
