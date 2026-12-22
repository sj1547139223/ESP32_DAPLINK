#include "tc_portmap.h"

#include <errno.h>
#include <fcntl.h>
#include <stddef.h>
#include <string.h>
#include <unistd.h>
#include "esp_random.h"
#include "lwip/inet.h"
#include "lwip/sockets.h"

/* RFC 6887 (PCP), RFC 6886 (NAT-PMP), and gateway-only UPnP IGD fallback.
 * Queue one transaction at a time on a control socket bound to station IPv4. */
enum { IDLE, PCP_ANNOUNCE, PCP_MAP, PMP_ADDRESS, PMP_MAP, UPNP_RUN, UPNP_MAP };
enum { GW_PORT = 5351, REQUEST_SECONDS = 600, RETRY_MS = 60000,
       MAX_TRIES = 3, PCP_MAX_SIZE = 1100 };
static const uint8_t mapped_prefix[12] = { [10] = 0xff, [11] = 0xff };

static uint16_t read16(const uint8_t *p)
{
    return (uint16_t)(((uint16_t)p[0] << 8) | p[1]);
}

static uint32_t read32(const uint8_t *p)
{
    return ((uint32_t)read16(p) << 16) | read16(p + 2);
}

static void write16(uint8_t *p, uint16_t v)
{
    p[0] = (uint8_t)(v >> 8);
    p[1] = (uint8_t)v;
}

static void write32(uint8_t *p, uint32_t v)
{
    write16(p, (uint16_t)(v >> 16));
    write16(p + 2, (uint16_t)v);
}

static bool unicast_v4(uint32_t ip)
{
    return ip >= 0x01000000 && (ip >> 24) != 127 && ip < 0xe0000000;
}

static bool public_v4(uint32_t ip)
{
    /* Exclude shared, private, link-local and special-purpose IPv4 space. */
    return unicast_v4(ip) && (ip >> 24) != 10 && (ip & 0xffc00000) != 0x64400000 &&
           (ip >> 16) != 0xa9fe && (ip & 0xfff00000) != 0xac100000 &&
           (ip >> 16) != 0xc0a8 && (ip >> 8) != 0xc00000 && (ip >> 8) != 0xc00002 &&
           (ip >> 8) != 0xc05863 && (ip & 0xfffe0000) != 0xc6120000 &&
           (ip >> 8) != 0xc63364 && (ip >> 8) != 0xcb0071;
}

static bool is_pcp(uint8_t op)
{
    return op == PCP_ANNOUNCE || op == PCP_MAP;
}

static void close_socket(tc_portmap_t *s)
{
    if (s->fd >= 0) close(s->fd);
    s->fd = -1;
}

static bool open_socket(tc_portmap_t *s)
{
    struct sockaddr_in local = { .sin_family = AF_INET };
    local.sin_addr.s_addr = s->station_nbo;
    s->fd = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    if (s->fd < 0) return false;
    int flags = fcntl(s->fd, F_GETFL, 0);
    if (flags < 0 || fcntl(s->fd, F_SETFL, flags | O_NONBLOCK) < 0 ||
        bind(s->fd, (struct sockaddr *)&local, sizeof(local)) < 0) {
        close_socket(s);
        return false;
    }
    return true;
}

static bool send_request(tc_portmap_t *s, uint8_t op, uint32_t lifetime)
{
    uint8_t b[60] = {0};
    size_t len;
    uint16_t suggest = lifetime ? s->public_port : 0;
    if (is_pcp(op)) {
        b[0] = 2;
        memcpy(b + 8, mapped_prefix, sizeof(mapped_prefix));
        memcpy(b + 20, &s->station_nbo, 4);
        len = 24;
        if (op == PCP_MAP) {
            b[1] = 1;
            write32(b + 4, lifetime);
            memcpy(b + 24, s->nonce, sizeof(s->nonce));
            b[36] = IPPROTO_UDP;
            write16(b + 40, s->local_port);
            write16(b + 42, suggest);
            if (lifetime) {
                memcpy(b + 44, mapped_prefix, sizeof(mapped_prefix));
                write32(b + 56, s->public_ipv4_hbo);
            }
            len = 60;
        }
    } else if (op == PMP_MAP) {
        b[1] = 1; /* NAT-PMP opcode 1 specifically requests UDP. */
        write16(b + 4, s->local_port);
        write16(b + 6, suggest);
        write32(b + 8, lifetime);
        len = 12;
    } else {
        len = 2; /* NAT-PMP external-address query. */
    }
    struct sockaddr_in dst = { .sin_family = AF_INET, .sin_port = htons(GW_PORT) };
    dst.sin_addr.s_addr = s->gateway_nbo;
    return sendto(s->fd, b, len, 0, (struct sockaddr *)&dst, sizeof(dst)) == (ssize_t)len;
}

void tc_portmap_init(tc_portmap_t *s)
{
    memset(s, 0, sizeof(*s));
    s->fd = -1;
    s->status = "off";
    tc_upnp_init(&s->upnp);
}

const char *tc_portmap_status(const tc_portmap_t *s)
{
    return s->status;
}

void tc_portmap_stop(tc_portmap_t *s, uint64_t now, uint32_t station_nbo, uint32_t gateway_nbo)
{
    if (s->owner && now < s->lease_until_ms && s->station_nbo == station_nbo &&
        s->gateway_nbo == gateway_nbo) {
        if (s->owner == UPNP_MAP) {
            tc_upnp_release_sync(&s->upnp, s->public_port);
        } else if (s->fd >= 0 || open_socket(s)) {
            send_request(s, s->owner, 0);
        }
    }
    tc_upnp_reset(&s->upnp);
    close_socket(s);
    tc_portmap_init(s);
}

static void withdraw(tc_portmap_t *s)
{
    s->public_ipv4_hbo = 0;
    s->public_port = 0;
    s->owner = IDLE;
    s->lease_until_ms = 0;
}

static void schedule_op(tc_portmap_t *s, uint8_t op, uint64_t when)
{
    s->op = op;
    s->attempts = 0;
    s->awaiting = false;
    s->next_ms = when;
}

static void wait_until(tc_portmap_t *s, uint64_t when, const char *status)
{
    schedule_op(s, IDLE, when);
    s->status = status;
    if (!s->owner) close_socket(s);
}

/* Protocols may have independent epoch clocks. Compare only responses
 * from the same protocol using RFC 6887 §8.5 / RFC 6886 §3.6. */
static bool epoch_changed(tc_portmap_t *s, uint8_t op, uint32_t epoch, uint64_t now)
{
    uint8_t proto = is_pcp(op) ? PCP_MAP : PMP_MAP;
    bool reboot = false;
    if (s->epoch_proto == proto) {
        int64_t server = (int64_t)epoch - s->epoch;
        int64_t client = (int64_t)((now - s->epoch_at_ms) / 1000);
        if (proto == PCP_MAP) {
            reboot = server < -1 || client + 2 < server - server / 16 ||
                     server + 2 < client - client / 16;
        } else {
            reboot = server + 2 < client * 7 / 8;
        }
    }
    s->epoch_proto = proto;
    s->epoch_at_ms = now;
    s->epoch = epoch;
    if (reboot) {
        withdraw(s);
        s->pmp_ip_hbo = 0;
        wait_until(s, now + esp_random() % 5001, "gateway-restarted");
    }
    return reboot;
}

static const char *capabilities(const tc_portmap_t *s)
{
    if (s->pcp_seen && s->pmp_seen) return "pcp+nat-pmp";
    if (s->pcp_seen) return "pcp";
    if (s->pmp_seen) return "nat-pmp";
    return "unavailable";
}

static void reject(tc_portmap_t *s, uint64_t now, const char *reason, uint32_t delay_s)
{
    withdraw(s);
    if (delay_s < RETRY_MS / 1000) delay_s = RETRY_MS / 1000;
    if (delay_s > 86400) delay_s = 86400;
    wait_until(s, now + delay_s * 1000ULL, reason);
}

static void grant(tc_portmap_t *s, uint8_t op, uint32_t ip, uint16_t port,
                  uint32_t life, uint64_t now, bool solicited)
{
    /* Base a reply on its earliest request. Duplicated, unsolicited PCP
     * mapping updates can shorten the lease but never extend its expiry. */
    if (life > REQUEST_SECONDS) life = REQUEST_SECONDS;
    uint64_t until = (solicited ? s->sent_ms : now) + life * 1000ULL;
    if (!solicited && until > s->lease_until_ms) until = s->lease_until_ms;
    if (!life || until <= now) {
        reject(s, now, "expired", 0);
        return;
    }
    if (!port) return;
    if (!unicast_v4(ip)) {
        send_request(s, op, 0); /* Confirmed grant, invalid WAN address. */
        reject(s, now, "non-public", 0);
        return;
    }
    bool is_pub = public_v4(ip);
    s->gw_ext_ip_hbo = ip;
    s->owner = op;
    s->public_ipv4_hbo = ip;
    s->public_port = port;
    s->lease_until_ms = until;
    uint64_t left = until - now;
    uint64_t renew = left / 2;
    if (op == PCP_MAP) renew += esp_random() % (left / 8 + 1);
    if (renew < 4000) renew = 4000;
    uint64_t next = now + renew;
    if (!solicited && s->next_ms < next) next = s->next_ms;
    const char *st = op == PCP_MAP ? (is_pub ? "pcp-mapped" : "pcp-mapped-priv") :
                     op == PMP_MAP ? (is_pub ? "nat-pmp-mapped" : "nat-pmp-mapped-priv") :
                                     (is_pub ? "upnp-mapped" : "upnp-mapped-priv");
    wait_until(s, next, st);
}

/* No PCP options are requested. Unknown optional TLVs may be ignored
 * after bounds checking. A mandatory option can change the mapping. */
static bool valid_options(const uint8_t *b, size_t len, size_t pos)
{
    if (len < pos || len > PCP_MAX_SIZE || len % 4 != 0) return false;
    while (pos < len) {
        size_t padded = (read16(b + pos + 2) + 3u) & ~3u;
        if (b[pos] < 128 || padded > len - pos - 4) return false;
        pos += 4 + padded;
    }
    return true;
}

static void receive_pcp(tc_portmap_t *s, const uint8_t *b, size_t len, uint64_t now)
{
    uint8_t op;
    if (b[1] == 0x80) op = PCP_ANNOUNCE;
    else if (b[1] == 0x81) op = PCP_MAP;
    else return;
    bool solicited = s->awaiting && s->op == op;
    if (!solicited && s->owner != PCP_MAP) return;
    if (!valid_options(b, len, op == PCP_MAP ? 60 : 24)) return;
    if (op == PCP_MAP && (b[36] != IPPROTO_UDP || read16(b + 40) != s->local_port ||
                          memcmp(b + 24, s->nonce, sizeof(s->nonce)) != 0)) return;
    uint32_t life = read32(b + 4);
    if (op == PCP_ANNOUNCE && !b[3] && life) return;
    if (op == PCP_MAP && !b[3] && life &&
        (!read16(b + 42) || memcmp(b + 44, mapped_prefix, sizeof(mapped_prefix)) != 0)) return;
    if (epoch_changed(s, op, read32(b + 8), now)) return;

    if (op == PCP_ANNOUNCE && !solicited) return;
    if (b[3] && !(op == PCP_ANNOUNCE && b[3] == 4)) {
        /* An explicit refusal also precludes fallback through NAT-PMP. */
        reject(s, now, b[3] == 2 ? "denied" : "pcp-error", life);
    } else if (op == PCP_ANNOUNCE) {
        s->pcp_seen = true;
        schedule_op(s, s->mode == TC_PORTMAP_LEASE ? PCP_MAP : PMP_ADDRESS, now);
    } else {
        grant(s, PCP_MAP, read32(b + 56), read16(b + 42), life, now, solicited);
    }
}

static void receive_pmp(tc_portmap_t *s, const uint8_t *b, size_t len, uint64_t now)
{
    uint16_t result = read16(b + 2);
    /* The RFC 6886 version-negotiation response is eight bytes, opcode 0.
     * Some implementations set the response bit as for ordinary replies. */
    if (len == 8 && (b[1] == 0 || b[1] == 0x80) && result == 1 &&
        s->op == PCP_ANNOUNCE && s->awaiting) {
        schedule_op(s, PMP_ADDRESS, now);
        return;
    }
    uint8_t op;
    if (b[1] == 0x80 && len == 12) op = PMP_ADDRESS;
    else if (b[1] == 0x81 && len == 16 && read16(b + 8) == s->local_port) op = PMP_MAP;
    else return;
    bool solicited = s->awaiting && s->op == op;
    if (!solicited && !(op == PMP_ADDRESS && s->owner == PMP_MAP)) return;
    if (op == PMP_MAP && !result && read32(b + 12) && !read16(b + 10)) return;
    if (epoch_changed(s, op, read32(b + 4), now)) return;
    if (!solicited && (result || read32(b + 8) == s->public_ipv4_hbo)) return;
    if (result) {
        reject(s, now, result == 2 ? "denied" : "nat-pmp-error", 0);
    } else if (op == PMP_MAP) {
        grant(s, PMP_MAP, s->pmp_ip_hbo, read16(b + 10), read32(b + 12), now, true);
    } else {
        s->pmp_seen = true;
        s->pmp_ip_hbo = read32(b + 8);
        s->gw_ext_ip_hbo = s->pmp_ip_hbo;
        if (s->mode == TC_PORTMAP_DISCOVER) {
            const char *status = capabilities(s);
            if (!public_v4(s->pmp_ip_hbo)) status = s->pcp_seen ? "pcp+nat-pmp-non-public" : "nat-pmp-non-public";
            wait_until(s, now + RETRY_MS, status);
        } else if (!unicast_v4(s->pmp_ip_hbo)) {
            if (s->owner == PMP_MAP) send_request(s, PMP_MAP, 0);
            reject(s, now, "non-public", 0);
        } else {
            if (s->public_ipv4_hbo != s->pmp_ip_hbo) withdraw(s);
            schedule_op(s, PMP_MAP, now);
        }
    }
}

static void receive_replies(tc_portmap_t *s, uint64_t now)
{
    uint8_t b[PCP_MAX_SIZE + 1]; /* Extra byte detects truncated oversize datagrams. */
    for (int i = 0; i < 4 && s->fd >= 0; ++i) {
        struct sockaddr_in src = {0};
        socklen_t src_len = sizeof(src);
        ssize_t n = recvfrom(s->fd, b, sizeof(b), 0, (struct sockaddr *)&src, &src_len);
        if (n < 0) {
            if (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
                close_socket(s);
                wait_until(s, now + RETRY_MS, "socket-error");
            }
            break;
        }
        if (src_len < sizeof(src) || src.sin_family != AF_INET || src.sin_port != htons(GW_PORT) ||
            src.sin_addr.s_addr != s->gateway_nbo || n < 4 || n > PCP_MAX_SIZE) continue;
        if (b[0] == 2) receive_pcp(s, b, (size_t)n, now);
        else if (b[0] == 0) receive_pmp(s, b, (size_t)n, now);
    }
}

static void step_upnp(tc_portmap_t *s, uint64_t now)
{
    tc_upnp_result_t r = tc_upnp_tick(&s->upnp, now);
    if (r == TC_UPNP_RES_PENDING) return;
    if (r == TC_UPNP_RES_DISCOVERED) {
        s->gw_ext_ip_hbo = s->upnp.ext_ip_hbo;
        wait_until(s, now + RETRY_MS, "upnp");
    } else if (r == TC_UPNP_RES_MAPPED) {
        s->sent_ms = now;
        grant(s, UPNP_MAP, s->upnp.ext_ip_hbo, s->upnp.ext_port, s->upnp.lease_s, now, true);
    } else if (r == TC_UPNP_RES_NON_PUBLIC) {
        s->gw_ext_ip_hbo = s->upnp.ext_ip_hbo;
        if (s->mode == TC_PORTMAP_DISCOVER) {
            wait_until(s, now + RETRY_MS, "upnp-non-public");
        } else {
            if (s->owner == UPNP_MAP) tc_upnp_release_sync(&s->upnp, s->public_port);
            reject(s, now, "non-public", 0);
        }
    } else if (r == TC_UPNP_RES_PERM_ONLY) {
        reject(s, now, "upnp-perm-only", 0);
    } else if (r == TC_UPNP_RES_DENIED) {
        reject(s, now, "denied", 0);
    } else if (r == TC_UPNP_RES_UNAVAILABLE) {
        if (s->owner == UPNP_MAP) {
            wait_until(s, now + RETRY_MS, "renew-retry");
        } else {
            wait_until(s, now + RETRY_MS, "unavailable");
        }
    } else {
        if (s->owner == UPNP_MAP) {
            wait_until(s, now + RETRY_MS, "renew-retry");
        } else {
            wait_until(s, now + RETRY_MS, "upnp-error");
        }
    }
}

static void drive(tc_portmap_t *s, uint64_t now)
{
    if (s->op == UPNP_RUN) return;
    if (s->op == IDLE) {
        if (s->owner == UPNP_MAP) {
            s->op = UPNP_RUN;
            tc_upnp_start_renew(&s->upnp, now, s->station_nbo, s->gateway_nbo,
                                s->local_port, s->public_port);
            return;
        } else if (s->owner) {
            /* NAT-PMP MAP acknowledges the port only. Read the WAN IP again
             * on every renewal before combining the address and port. */
            schedule_op(s, s->owner == PCP_MAP ? PCP_MAP : PMP_ADDRESS, now);
        } else {
            s->pcp_seen = s->pmp_seen = false;
            s->pmp_ip_hbo = 0;
            s->status = "probing";
            schedule_op(s, PCP_ANNOUNCE, now);
        }
    }
    if (s->attempts >= MAX_TRIES) {
        if (s->op == PCP_ANNOUNCE) {
            schedule_op(s, PMP_ADDRESS, now);
        } else if (s->op == PMP_ADDRESS && !s->owner && !s->pcp_seen && !s->pmp_seen) {
            close_socket(s);
            s->op = UPNP_RUN;
            tc_upnp_start(&s->upnp, now, s->station_nbo, s->gateway_nbo,
                          s->local_port, s->public_port, s->mode == TC_PORTMAP_LEASE);
            return;
        } else {
            const char *status = capabilities(s);
            if (s->owner) status = "renew-retry";
            else if (s->op == PCP_MAP || s->op == PMP_MAP) status = "map-timeout";
            wait_until(s, now + RETRY_MS, status);
            return;
        }
    }
    if (s->fd < 0 && !open_socket(s)) {
        wait_until(s, now + RETRY_MS, "socket-error");
        return;
    }
    bool map = s->op == PCP_MAP || s->op == PMP_MAP;
    if (send_request(s, s->op, map ? REQUEST_SECONDS : 0) && !s->awaiting) {
        s->sent_ms = now;
        s->awaiting = true;
    }
    /* Bounded exponential retries. Give renewals at least four seconds
     * and jitter PCP requests to avoid synchronizing multiple clients. */
    unsigned delay = (is_pcp(s->op) ? 3000u : 250u) << s->attempts++;
    if (is_pcp(s->op)) delay = delay * 9 / 10 + esp_random() % (delay / 5 + 1);
    if (s->owner == PCP_MAP && delay < 4000) delay = 4000;
    s->next_ms = now + delay;
}

bool tc_portmap_tick(tc_portmap_t *s, uint64_t now, uint32_t station_nbo,
                     uint32_t gateway_nbo, uint16_t local_port, tc_portmap_mode_t mode)
{
    uint32_t old_ip = s->public_ipv4_hbo;
    uint16_t old_port = s->public_port;
    if (mode != TC_PORTMAP_DISCOVER && mode != TC_PORTMAP_LEASE) mode = TC_PORTMAP_OFF;
    if (mode != s->mode || station_nbo != s->station_nbo || gateway_nbo != s->gateway_nbo ||
        local_port != s->local_port) {
        tc_portmap_stop(s, now, station_nbo, gateway_nbo);
        s->station_nbo = station_nbo;
        s->gateway_nbo = gateway_nbo;
        s->local_port = local_port;
        s->mode = mode;
        if (mode == TC_PORTMAP_LEASE) esp_fill_random(s->nonce, sizeof(s->nonce));
    }
    if (mode == TC_PORTMAP_OFF) {
        s->status = "off";
    } else if (!unicast_v4(ntohl(gateway_nbo)) || !unicast_v4(ntohl(station_nbo)) ||
               station_nbo == gateway_nbo || !local_port) {
        s->status = local_port ? "no-gateway" : "no-udp";
    } else {
        if (s->owner && now >= s->lease_until_ms) {
            withdraw(s);
            tc_upnp_reset(&s->upnp);
            wait_until(s, now + 4000, "expired");
        }
        if (s->op == UPNP_RUN) {
            step_upnp(s, now);
        } else {
            if (s->fd >= 0) receive_replies(s, now);
            if (now >= s->next_ms) drive(s, now);
        }
    }
    return old_ip != s->public_ipv4_hbo || old_port != s->public_port;
}
