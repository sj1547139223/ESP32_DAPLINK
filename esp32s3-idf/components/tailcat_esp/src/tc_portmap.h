#pragma once

#include <stdbool.h>
#include <stdint.h>
#include "tailcat_portmap_mode.h"
#include "tc_upnp.h"

#ifdef __cplusplus
extern "C" {
#endif

/* Single-owner state. Only public_ipv4_hbo and public_port are endpoints
 * for callers. Both are in host byte order and are zero without a lease. */
typedef struct {
    uint32_t public_ipv4_hbo;
    uint16_t public_port;
    uint32_t gw_ext_ip_hbo;

    int fd;
    tc_portmap_mode_t mode;
    uint32_t station_nbo, gateway_nbo;
    uint16_t local_port;
    uint8_t nonce[12];
    uint8_t op, owner, attempts;
    bool awaiting, pcp_seen, pmp_seen;
    uint32_t pmp_ip_hbo;
    uint32_t epoch;
    uint8_t epoch_proto;
    uint64_t epoch_at_ms, sent_ms, next_ms, lease_until_ms;
    const char *status;
    tc_upnp_t upnp;
} tc_portmap_t;

void tc_portmap_init(tc_portmap_t *s);

/* Call regularly with the station's current IPv4 and default router in
 * network byte order, or zero on disconnect. local_udp_port is the active
 * WireGuard socket's port in host byte order. Returns true on a change to
 * the advertised endpoint, including withdrawal. */
bool tc_portmap_tick(tc_portmap_t *s, uint64_t now_ms, uint32_t station_ip_nbo,
                     uint32_t gateway_nbo, uint16_t local_udp_port, tc_portmap_mode_t mode);

/* Best-effort release only while still on the same network. */
void tc_portmap_stop(tc_portmap_t *s, uint64_t now_ms, uint32_t station_ip_nbo,
                     uint32_t gateway_nbo);
const char *tc_portmap_status(const tc_portmap_t *s);

#ifdef __cplusplus
}
#endif
