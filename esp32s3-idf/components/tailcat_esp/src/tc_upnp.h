#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Strictly gateway-only, non-blocking UPnP IGD v1/v2 client.
 * Only accepts SSDP responses and HTTP/SOAP endpoints hosted on gateway_nbo. */

#define TC_UPNP_MAX_PATH 128
#define TC_UPNP_MAX_SVC  64
#define TC_UPNP_MAX_SVCS 2

typedef struct {
    char service_type[TC_UPNP_MAX_SVC];
    char control_path[TC_UPNP_MAX_PATH];
    uint16_t control_port;
} tc_upnp_service_t;

typedef enum {
    TC_UPNP_RES_PENDING = 0,
    TC_UPNP_RES_DISCOVERED,     /* discover-only succeeded (ext_ip_hbo valid) */
    TC_UPNP_RES_MAPPED,         /* lease granted (ext_ip_hbo, ext_port, lease_s) */
    TC_UPNP_RES_UNAVAILABLE,    /* gateway did not advertise a usable IGD service */
    TC_UPNP_RES_NON_PUBLIC,     /* gateway WAN IP is non-public/CGNAT */
    TC_UPNP_RES_PERM_ONLY,      /* gateway rejected finite lease (SOAP error 725) */
    TC_UPNP_RES_DENIED,         /* gateway rejected mapping (SOAP error 606/716/etc) */
    TC_UPNP_RES_ERROR,          /* HTTP/SOAP/socket failure */
} tc_upnp_result_t;

typedef struct {
    int fd;
    uint8_t stage;              /* internal state machine stage */
    uint8_t ssdp_tries;
    bool want_lease;
    bool port_conflict_retried;

    uint32_t station_nbo;
    uint32_t gateway_nbo;
    uint16_t local_port;
    uint16_t ext_port;
    uint32_t ext_ip_hbo;
    uint32_t lease_s;

    uint16_t desc_port;
    char desc_path[TC_UPNP_MAX_PATH];

    uint16_t url_base_port;
    char url_base_path[TC_UPNP_MAX_PATH];

    tc_upnp_service_t services[TC_UPNP_MAX_SVCS];
    uint8_t service_count;
    uint8_t service_idx;

    uint64_t deadline_ms;
    uint64_t next_ssdp_ms;

    /* Non-blocking TCP HTTP state */
    bool tcp_connected;
    bool http_headers_done;
    bool http_chunked;
    bool http_has_clen;
    uint16_t http_status;
    size_t http_clen;
    size_t http_body_rx;
    size_t tx_len;
    size_t tx_sent;
    char tx_buf[1280];

    /* Header line / chunk framing parser */
    char line_buf[192];
    size_t line_len;
    uint8_t chunk_state;        /* 0=size, 1=data, 2=crlf, 3=done */
    size_t chunk_rem;

    /* Streaming XML parser */
    uint8_t xml_mode;           /* 0=text, 1=tag */
    bool in_service;
    uint8_t capture_kind;       /* 0=none, 1=urlbase, 2=svctype, 3=ctlurl, 4=extip, 5=errcode */
    char tag_buf[48];
    size_t tag_len;
    char val_buf[TC_UPNP_MAX_PATH];
    size_t val_len;
    char cur_svc_type[TC_UPNP_MAX_SVC];
    char cur_ctl_url[TC_UPNP_MAX_PATH];
    char ext_ip_str[24];
    int soap_error;
} tc_upnp_t;

void tc_upnp_init(tc_upnp_t *u);
void tc_upnp_reset(tc_upnp_t *u);

/* Begin a full discovery (+ optional lease) cycle against gateway_nbo. */
void tc_upnp_start(tc_upnp_t *u, uint64_t now_ms, uint32_t station_nbo,
                   uint32_t gateway_nbo, uint16_t local_port,
                   uint16_t preferred_ext_port, bool want_lease);

/* Renew an existing UPnP lease using the previously discovered control URL
 * (falls back to full discovery if no service is cached). */
void tc_upnp_start_renew(tc_upnp_t *u, uint64_t now_ms, uint32_t station_nbo,
                         uint32_t gateway_nbo, uint16_t local_port,
                         uint16_t current_ext_port);

/* Advance the non-blocking state machine. Never blocks. */
tc_upnp_result_t tc_upnp_tick(tc_upnp_t *u, uint64_t now_ms);

/* Best-effort DeletePortMapping when tearing down on the same gateway. */
void tc_upnp_release_sync(tc_upnp_t *u, uint16_t ext_port);

#ifdef __cplusplus
}
#endif
