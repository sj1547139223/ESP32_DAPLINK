#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include "esp_err.h"
#include "tailcat_portmap_mode.h"

#ifdef __cplusplus
extern "C" {
#endif

typedef void (*tailcat_esp_ready_cb_t)(const char *invite, const char *ipv6_str, void *ctx);

typedef struct {
    const char *derp_host;        /* Default: CONFIG_DAPLINK_TAILCAT_DERP_HOST ("tc304a.ipn.dev") */
    uint32_t derp_ipv4_nbo;       /* Optional static IPv4 address in network byte order */
    uint16_t derp_port;           /* Default: 443 */
    uint16_t stun_port;           /* Default: 3478 (0 disables STUN on DERP host) */
    bool verify_cert;             /* Default: true; false sets InsecureForTests in invite */
    const char *sntp_server;      /* Default: "ntp.aliyun.com" */
    const char *pair_key;         /* Optional: deterministic pairing passphrase (>=6 chars) */
    bool persist_keys_nvs;        /* Default: true (stable invite across reboots) */
    tailcat_esp_ready_cb_t on_ready;
    void *on_ready_ctx;
    tc_portmap_mode_t portmap_mode; /* Default: discover only. */
} tailcat_esp_config_t;

void tailcat_esp_config_default(tailcat_esp_config_t *cfg);

/* Synchronously load/create persistent keys in NVS and prepare the tc... invite
 * string (requires NVS initialized; does not start network tasks). */
esp_err_t tailcat_esp_prepare_invite(const tailcat_esp_config_t *cfg);

/* Start Tailcat server tasks after Wi-Fi STA has obtained an IPv4 address. */
esp_err_t tailcat_esp_start(const tailcat_esp_config_t *cfg);

/* Stop Tailcat server tasks and release resources. */
void tailcat_esp_stop(void);

/* Notify Tailcat engine when Wi-Fi STA disconnects or obtains a new IPv4 lease
 * so DERP, STUN, portmap, and peer CallMeMaybe recover immediately. */
void tailcat_esp_notify_net_change(bool connected);

/* True when DERP is connected and the IPv6 WireGuard netif is up. */
bool tailcat_esp_is_ready(void);

/* True when at least one peer currently has a confirmed direct UDP path. */
bool tailcat_esp_has_direct_peer(void);

/* Returns the full self-contained "tc..." tailcat invite address ("" if not initialized). */
const char *tailcat_esp_get_invite(void);

/* Returns our synthetic IPv6 address (fd7a:115c:a1e0::...) as a string. */
const char *tailcat_esp_get_ipv6_str(void);

/* Rotates the WireGuard PSK in NVS and regenerates the invite string. */
esp_err_t tailcat_esp_rotate_psk(void);

/* Returns the number of registered peers (clients that completed MEOW). */
int tailcat_esp_peer_count(void);

/* Formats compact Tailcat/WireGuard IPv6 diagnostic counters into buf. */
void tailcat_esp_format_diag(char *buf, size_t buf_size);

#ifdef __cplusplus
}
#endif
