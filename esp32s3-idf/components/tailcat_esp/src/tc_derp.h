#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include "esp_err.h"

#ifdef __cplusplus
extern "C" {
#endif

typedef struct tc_derp_client tc_derp_client_t;

typedef void (*tc_derp_recv_cb_t)(const uint8_t src_pubkey[32],
                                  const uint8_t *payload,
                                  size_t payload_len,
                                  void *ctx);

typedef void (*tc_derp_state_cb_t)(bool connected, void *ctx);

typedef struct {
    const char *host;
    uint32_t ipv4_nbo;
    uint16_t port;
    bool verify_cert;
    uint8_t node_priv[32];
    uint8_t node_pub[32];
    tc_derp_recv_cb_t on_recv;
    tc_derp_state_cb_t on_state;
    void *cb_ctx;
} tc_derp_config_t;

tc_derp_client_t *tc_derp_start(const tc_derp_config_t *cfg);
void tc_derp_stop(tc_derp_client_t *client);
void tc_derp_force_reconnect(tc_derp_client_t *client);
bool tc_derp_is_connected(const tc_derp_client_t *client);
/* IPv4 address of the last successful DERP session, in network byte order. */
uint32_t tc_derp_remote_ipv4(const tc_derp_client_t *client);
void tc_derp_get_diag(const tc_derp_client_t *client, int *stage, int *last_err,
                      uint32_t *dns_ms);

/* Thread-safe non-blocking enqueue for DERP SendPacket (type 0x04). */
esp_err_t tc_derp_send_packet(tc_derp_client_t *client,
                              const uint8_t dest_pubkey[32],
                              const uint8_t *data,
                              size_t len);

#ifdef __cplusplus
}
#endif
