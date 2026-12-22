#include "tailcat_esp.h"

#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/time.h>
#include <time.h>
#include <unistd.h>

#include "esp_crc.h"
#include "esp_log.h"
#include "esp_netif.h"
#include "esp_random.h"
#include "esp_sntp.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "freertos/semphr.h"
#include "freertos/task.h"
#include "lwip/inet.h"
#include "lwip/ip6_addr.h"
#include "lwip/netif.h"
#include "lwip/pbuf.h"
#include "lwip/sockets.h"
#include "lwip/sys.h"
#include "lwip/tcpip.h"
#include "lwip/udp.h"
#include "nacl_box.h"
#include "nvs.h"
#include "nvs_flash.h"
#include "tc_cbor_invite.h"
#include "tc_derp.h"
#include "tc_portmap.h"
#include "wireguard.h"
#include "wireguardif.h"

extern void wireguardif_network_rx(void *arg, struct udp_pcb *pcb,
                                   struct pbuf *p, const ip_addr_t *addr, u16_t port);
extern void wireguardif_set_udp_output(struct netif *netif, wireguard_udp_output_fn fn, void *ctx);
extern void wireguardif_set_udp_output_pbuf(struct netif *netif, wireguard_udp_output_pbuf_fn fn, void *ctx);

static const char *TAG = "tailcat_esp";

#define TC_NVS_NS                "tailcat"
#define TC_NVS_KEY_NODE_PRIV     "node_priv"
#define TC_NVS_KEY_PSK           "psk"
#define TC_UDP_PORT              51820
#define TC_MAX_PEERS             4
#define TC_MAX_PEER_EPS          12
#define TC_LOCAL_CMM_BYTES       (2 + 3 * 18) /* LAN, STUN and leased endpoint */
#define TC_DERP_RX_QUEUE_DEPTH   24
#define TC_DERP_START_RETRY_MS   5000
#define TC_STUN_REFRESH_MS       30000
#define TC_PROBE_WINDOW_MS       2500
#define TC_DISCOVERY_REFRESH_MS  30000
#define TC_DISCOVERY_ATTEMPTS    3
#define TC_DISCO_HEARTBEAT_MS    10000
#define TC_DIRECT_STALE_MS       25000

static const uint8_t kMeowMagic[4] = { 'm', 'e', 'o', 'w' };
#define MEOW_TYPE_PING  0x01
#define MEOW_TYPE_PONG  0x02

static const uint8_t kDiscoMagic[6] = { 'T', 'S', 0xf0, 0x9f, 0x92, 0xac };
#define DISCO_MSG_PING          0x01
#define DISCO_MSG_PONG          0x02
#define DISCO_MSG_CALL_ME_MAYBE 0x03

#define STUN_MAGIC_COOKIE            0x2112A442UL
#define STUN_BINDING_RESPONSE        0x0101
#define STUN_ATTR_MAPPED_ADDRESS     0x0001
#define STUN_ATTR_XOR_MAPPED_ADDRESS 0x0020
#define STUN_ATTR_SOFTWARE           0x8022
#define STUN_ATTR_FINGERPRINT        0x8028
#define STUN_FINGERPRINT_XOR         0x5354554EUL

typedef struct {
    uint32_t ip_hbo; /* host byte order */
    uint16_t port;
} tc_ep4_t;

typedef struct {
    tc_ep4_t ep;
    uint8_t txid[12];
    uint64_t expires_ms;
    bool awaiting_pong;
} tc_probe_t;

typedef struct {
    bool active;
    uint8_t node_pub[32];
    uint8_t disco_pub[32];
    uint8_t instance_id[8];
    uint8_t ip6[16];
    uint8_t wg_peer_idx;

    tc_ep4_t endpoints[TC_MAX_PEER_EPS];
    int endpoint_count;

    bool direct_ok;
    uint32_t direct_ip_hbo;
    uint16_t direct_port;
    uint64_t last_direct_rx_ms;
    uint64_t last_disco_tx_ms;
    /* Keep advertised candidates separate from live challenges. Leave room
     * for a reverse probe and the current direct endpoint. */
    tc_probe_t probes[TC_MAX_PEER_EPS + 2];
    uint64_t next_reverse_ms;
    uint64_t next_probe_ms;
    uint64_t next_cmm_ms;
    uint64_t allow_stun_adv_ms;
    uint32_t peer_pub_ip_hbo;
    bool same_wan_ip;
    unsigned probe_rounds;
} tc_peer_t;

typedef struct {
    uint8_t src_pubkey[32];
    uint8_t *data;
    size_t len;
} tc_derp_rx_msg_t;

static struct {
    bool started;
    volatile bool stop_requested;
    volatile bool wg_ready;
    volatile bool derp_ready;
    uint32_t net_changed;
    volatile bool derp_reconnected;

    char derp_host[128];
    uint32_t derp_ipv4_nbo;
    uint16_t derp_port;
    uint16_t stun_port;
    bool verify_cert;
    char sntp_server[64];
    char pair_key[128];
    bool keys_preloaded;
    bool persist_keys_nvs;
    tailcat_esp_ready_cb_t on_ready;
    void *on_ready_ctx;
    bool ready_cb_fired;

    uint8_t node_priv[32];
    uint8_t node_pub[32];
    uint8_t disco_priv[32];
    uint8_t disco_pub[32];
    uint8_t psk[32];
    uint8_t self_ip6[16];
    char self_ip6_str[48];
    char invite[512];

    struct netif *wg_netif;
    struct udp_pcb *wg_output_pcb;
    tc_derp_client_t *derp;
    int udp_sock;
    QueueHandle_t derp_rx_queue;
    TaskHandle_t task;

    tc_portmap_t portmap;
    tc_portmap_mode_t portmap_mode;
    const char *portmap_status;
    uint32_t stun_pub_ip_hbo;
    uint16_t stun_pub_port;
    uint8_t stun_txid[12];
    uint32_t stun_server_nbo;
    uint64_t stun_expires_ms;
    uint64_t next_stun_ms;
    unsigned stun_attempts;
    uint32_t stun_tx, stun_rx, cmm_tx, cmm_rx, ping_tx, ping_rx, pong_rx;
    uint32_t disco_udp_header, disco_udp_unknown, disco_udp_auth_fail;

    tc_peer_t peers[TC_MAX_PEERS];
    uint32_t udp_data_tx;
    uint32_t derp_data_tx;
    volatile uint32_t ip6_hook_hits;
    volatile uint32_t derp_rx_cnt;
    volatile uint32_t meow_rx_cnt;
} s_tc;

static uint64_t now_ms(void)
{
    return (uint64_t)(esp_timer_get_time() / 1000LL);
}

/* ============================================================================
 * lwIP IPv6 Routing Hook for Tailcat ULA range fd7a:115c:a1e0::/48
 * ========================================================================== */
#if LWIP_IPV6 && defined(CONFIG_LWIP_HOOK_IP6_ROUTE_DEFAULT)
struct netif *lwip_hook_ip6_route(const ip6_addr_t *src, const ip6_addr_t *dest)
{
    LWIP_UNUSED_ARG(src);
    if (!s_tc.wg_ready || !s_tc.wg_netif || !dest) {
        return NULL;
    }
    const uint8_t *b = (const uint8_t *)dest->addr;
    if (b[0] == 0xfd && b[1] == 0x7a && b[2] == 0x11 &&
        b[3] == 0x5c && b[4] == 0xa1 && b[5] == 0xe0) {
        s_tc.ip6_hook_hits++;
        return s_tc.wg_netif;
    }
    return NULL;
}
#endif

#if LWIP_IPV6 && defined(CONFIG_LWIP_HOOK_IP6_INPUT_DEFAULT)
/* ESP-IDF's default lwip_hook_ip6_input drops all incoming IPv6 packets on any
 * netif whose ip6_addr[0] (link-local slot) is all zeros. Always accept packets
 * arriving on the Tailcat WireGuard tunnel netif; preserve default behavior for
 * all other interfaces. */
int lwip_hook_ip6_input(struct pbuf *p, struct netif *inp)
{
    if (s_tc.wg_netif && inp == s_tc.wg_netif) {
        return 0;
    }
    if (ip6_addr_isany(ip_2_ip6(&inp->ip6_addr[0]))) {
        pbuf_free(p);
        return 1;
    }
    return 0;
}
#endif

/* ============================================================================
 * Key Generation & NVS Persistence
 * ========================================================================== */
static void regenerate_derived_and_invite(void)
{
    tc_curve25519_public(s_tc.node_priv, s_tc.node_pub);
    tc_derive_disco_key(s_tc.node_priv, s_tc.disco_priv, s_tc.disco_pub);
    tc_addr_for_key(s_tc.node_pub, s_tc.self_ip6);
    tc_format_ipv6(s_tc.self_ip6, s_tc.self_ip6_str, sizeof(s_tc.self_ip6_str));
    tc_encode_invite(s_tc.node_pub, s_tc.disco_pub, s_tc.psk,
                     s_tc.derp_host, s_tc.derp_port, s_tc.stun_port,
                     !s_tc.verify_cert,
                     s_tc.invite, sizeof(s_tc.invite));
}

static void load_or_create_keys(void)
{
    if (s_tc.keys_preloaded) {
        regenerate_derived_and_invite();
        return;
    }
    if (s_tc.pair_key[0] != '\0') {
        if (tc_derive_keys_from_pair_key(s_tc.pair_key, s_tc.node_priv, s_tc.psk)) {
            ESP_LOGI(TAG, "Derived Tailcat identity from pair_key (len=%u)",
                     (unsigned)strlen(s_tc.pair_key));
            regenerate_derived_and_invite();
            return;
        }
        ESP_LOGW(TAG, "Ignoring pair_key (<6 non-whitespace chars); falling back to NVS keys");
    }

    bool loaded_priv = false;
    bool loaded_psk = false;

    if (s_tc.persist_keys_nvs) {
        nvs_handle_t h;
        if (nvs_open(TC_NVS_NS, NVS_READONLY, &h) == ESP_OK) {
            size_t len = 32;
            if (nvs_get_blob(h, TC_NVS_KEY_NODE_PRIV, s_tc.node_priv, &len) == ESP_OK && len == 32) {
                loaded_priv = true;
            }
            len = 32;
            if (nvs_get_blob(h, TC_NVS_KEY_PSK, s_tc.psk, &len) == ESP_OK && len == 32) {
                loaded_psk = true;
            }
            nvs_close(h);
        }
    }

    if (!loaded_priv) {
        esp_fill_random(s_tc.node_priv, 32);
        tc_curve25519_clamp(s_tc.node_priv);
    }
    if (!loaded_psk) {
        esp_fill_random(s_tc.psk, 32);
    }

    if (s_tc.persist_keys_nvs && (!loaded_priv || !loaded_psk)) {
        nvs_handle_t h;
        if (nvs_open(TC_NVS_NS, NVS_READWRITE, &h) == ESP_OK) {
            nvs_set_blob(h, TC_NVS_KEY_NODE_PRIV, s_tc.node_priv, 32);
            nvs_set_blob(h, TC_NVS_KEY_PSK, s_tc.psk, 32);
            nvs_commit(h);
            nvs_close(h);
        }
    }

    regenerate_derived_and_invite();
}

/* ============================================================================
 * Multi-server SNTP Time Sync (needed for TLS cert validation)
 * ========================================================================== */
static void sync_sntp_time(void)
{
    time_t now = 0;
    time(&now);
    if (now >= 1704067200LL) { /* >= 2024-01-01 */
        return;
    }

    if (!esp_sntp_enabled()) {
        esp_sntp_setoperatingmode(ESP_SNTP_OPMODE_POLL);
        const char *primary = s_tc.sntp_server[0] ? s_tc.sntp_server : "ntp.aliyun.com";
        esp_sntp_setservername(0, primary);
        esp_sntp_setservername(1, "cn.pool.ntp.org");
        esp_sntp_setservername(2, "time.cloudflare.com");
        esp_sntp_init();
    }

    ESP_LOGI(TAG, "Waiting for SNTP time sync (%s)...",
             s_tc.sntp_server[0] ? s_tc.sntp_server : "ntp.aliyun.com");
    for (int i = 0; i < 40 && !s_tc.stop_requested; ++i) {
        time(&now);
        if (now >= 1704067200LL) {
            ESP_LOGI(TAG, "SNTP synced: epoch=%lld", (long long)now);
            return;
        }
        vTaskDelay(pdMS_TO_TICKS(200));
    }
    ESP_LOGW(TAG, "SNTP sync timed out; continuing anyway");
}

/* ============================================================================
 * WireGuard netif Bring-up & Output Callbacks
 * ========================================================================== */
static err_t wg_derp_output_cb(const uint8_t *peer_public_key,
                               const uint8_t *data, size_t len, void *ctx)
{
    (void)ctx;
    if (!s_tc.derp || !tc_derp_is_connected(s_tc.derp)) {
        return ERR_CONN;
    }
    if (tc_derp_send_packet(s_tc.derp, peer_public_key, data, len) != ESP_OK) return ERR_MEM;
    if (len > 32 && data[0] == 4) {
        __atomic_add_fetch(&s_tc.derp_data_tx, 1, __ATOMIC_RELAXED);
    }
    return ERR_OK;
}

typedef struct {
    struct udp_pcb *pcb;
    struct pbuf *p;
    ip_addr_t dst;
    u16_t port;
    err_t result;
    SemaphoreHandle_t done;
} wg_udp_send_ctx_t;

static void wg_udp_sendto_in_tcpip(void *arg)
{
    wg_udp_send_ctx_t *sctx = (wg_udp_send_ctx_t *)arg;
    sctx->result = udp_sendto(sctx->pcb, sctx->p, &sctx->dst, sctx->port);
    xSemaphoreGive(sctx->done);
}

static err_t wg_udp_sendto_safe(struct pbuf *p, uint32_t dest_ip_nbo, uint16_t dest_port)
{
    if (!s_tc.wg_output_pcb) {
        return ERR_CONN;
    }
    ip_addr_t dst;
    IP_SET_TYPE_VAL(dst, IPADDR_TYPE_V4);
    ip4_addr_set_u32(ip_2_ip4(&dst), dest_ip_nbo);

    if (sys_thread_tcpip(LWIP_CORE_LOCK_QUERY_HOLDER)) {
        return udp_sendto(s_tc.wg_output_pcb, p, &dst, dest_port);
    }
    StaticSemaphore_t sem_buf;
    wg_udp_send_ctx_t sctx = {
        .pcb = s_tc.wg_output_pcb,
        .p = p,
        .dst = dst,
        .port = dest_port,
        .result = ERR_OK,
        .done = xSemaphoreCreateBinaryStatic(&sem_buf),
    };
    err_t err = tcpip_callback(wg_udp_sendto_in_tcpip, &sctx);
    if (err != ERR_OK) {
        vSemaphoreDelete(sctx.done);
        return err;
    }
    xSemaphoreTake(sctx.done, portMAX_DELAY);
    vSemaphoreDelete(sctx.done);
    return sctx.result;
}

static err_t wg_udp_output_pbuf_cb(uint32_t dest_ip, uint16_t dest_port, struct pbuf *q, void *ctx)
{
    (void)ctx;
    /* lwIP can prepend UDP/IP headers in place. Classify the WireGuard
     * payload before handing it off; the empty type-4 keepalive is 32 bytes. */
    bool is_data = q->tot_len > 32 && pbuf_get_at(q, 0) == 4;
    err_t result = wg_udp_sendto_safe(q, dest_ip, dest_port);
    if (result == ERR_OK && is_data) {
        __atomic_add_fetch(&s_tc.udp_data_tx, 1, __ATOMIC_RELAXED);
    }
    return result;
}

static err_t wg_udp_output_cb(uint32_t dest_ip, uint16_t dest_port,
                              const uint8_t *data, size_t len, void *ctx)
{
    (void)ctx;
    struct pbuf *p = pbuf_alloc(PBUF_TRANSPORT, (u16_t)len, PBUF_RAM);
    if (!p) {
        return ERR_MEM;
    }
    pbuf_take(p, data, (u16_t)len);
    err_t res = wg_udp_output_pbuf_cb(dest_ip, dest_port, p, ctx);
    pbuf_free(p);
    return res;
}

typedef struct {
    struct netif *netif;
    uint8_t ip6[16];
    SemaphoreHandle_t done;
} wg_up_ctx_t;

static void wg_bring_up_in_tcpip(void *arg)
{
    wg_up_ctx_t *ctx = (wg_up_ctx_t *)arg;
    /* Assign a unique netif->num so wg netif never collides with st0 (num=0). */
    u8_t candidate = 0;
    for (;;) {
        bool used = false;
        for (struct netif *n = netif_list; n != NULL; n = n->next) {
            if (n->num == candidate) {
                used = true;
                break;
            }
        }
        if (!used || candidate == 254) {
            ctx->netif->num = candidate;
            break;
        }
        candidate++;
    }
#if LWIP_IPV6 && LWIP_ND6_ALLOW_RA_UPDATES
    ctx->netif->mtu6 = ctx->netif->mtu;
#endif
    ctx->netif->next = netif_list;
    netif_list = ctx->netif;
    netif_set_up(ctx->netif);
    netif_set_link_up(ctx->netif);
#if LWIP_IPV6
    ip6_addr_t a;
    memset(&a, 0, sizeof(a));
    memcpy(a.addr, ctx->ip6, 16);
    s8_t idx = -1;
    if (netif_add_ip6_address(ctx->netif, &a, &idx) == ERR_OK && idx >= 0) {
        /* Set state directly to avoid ESP-IDF's esp_netif_internal_nd6_cb
         * treating netif->state as esp_netif_t. */
#if LWIP_IPV6_ADDRESS_LIFETIMES
        ctx->netif->ip6_addr_valid_life[idx] = IP6_ADDR_LIFE_STATIC;
        ctx->netif->ip6_addr_pref_life[idx] = IP6_ADDR_LIFE_STATIC;
#endif
        ctx->netif->ip6_addr_state[idx] = IP6_ADDR_PREFERRED;
    }
#endif
    s_tc.wg_output_pcb = udp_new();
    if (s_tc.wg_output_pcb) {
        s_tc.wg_output_pcb->local_port = TC_UDP_PORT;
        s_tc.wg_output_pcb->tos = 0xB8; /* DSCP EF */
    }
    xSemaphoreGive(ctx->done);
}

static esp_err_t init_wg_interface(void)
{
    char priv_b64[64];
    if (tc_base64_std_encode(s_tc.node_priv, 32, priv_b64, sizeof(priv_b64)) == 0) {
        return ESP_FAIL;
    }

    struct netif *nf = (struct netif *)calloc(1, sizeof(struct netif));
    if (!nf) {
        return ESP_ERR_NO_MEM;
    }

    struct wireguardif_init_data wg_init = {
        .private_key = priv_b64,
        .listen_port = TC_UDP_PORT,
        .bind_netif = NULL,
    };

    wireguardif_disable_socket_bind();
    nf->state = &wg_init;
    if (wireguardif_init(nf) != ERR_OK) {
        free(nf);
        return ESP_FAIL;
    }

    /* Placeholder IPv4; Tailcat runs IPv6-only inside WireGuard. */
    IP4_ADDR(&nf->ip_addr.u_addr.ip4, 100, 64, 0, 1);
    IP4_ADDR(&nf->netmask.u_addr.ip4, 255, 255, 255, 255);
    IP4_ADDR(&nf->gw.u_addr.ip4, 0, 0, 0, 0);
    nf->input = tcpip_input;

    StaticSemaphore_t sem_buf;
    wg_up_ctx_t ctx = {
        .netif = nf,
        .done = xSemaphoreCreateBinaryStatic(&sem_buf),
    };
    memcpy(ctx.ip6, s_tc.self_ip6, 16);
    if (tcpip_callback(wg_bring_up_in_tcpip, &ctx) != ERR_OK) {
        vSemaphoreDelete(ctx.done);
        free(nf);
        return ESP_FAIL;
    }
    xSemaphoreTake(ctx.done, portMAX_DELAY);
    vSemaphoreDelete(ctx.done);

    wireguardif_set_derp_output(nf, wg_derp_output_cb, NULL);
    wireguardif_set_udp_output(nf, wg_udp_output_cb, NULL);
    wireguardif_set_udp_output_pbuf(nf, wg_udp_output_pbuf_cb, NULL);

    s_tc.wg_netif = nf;
    s_tc.wg_ready = true;
    ESP_LOGI(TAG, "WireGuard IPv6 netif ready: [%s]", s_tc.self_ip6_str);
    return ESP_OK;
}

/* ============================================================================
 * STUN (RFC 5389) + LAN Endpoint Discovery
 * ========================================================================== */
static esp_netif_ip_info_t station_ipv4_info(void)
{
    esp_netif_ip_info_t info = {};
    esp_netif_t *sta = esp_netif_get_handle_from_ifkey("WIFI_STA_DEF");
    if (sta && esp_netif_is_netif_up(sta) && esp_netif_get_ip_info(sta, &info) == ESP_OK) return info;
    return (esp_netif_ip_info_t){0};
}

static bool is_valid_underlay_ip4(uint32_t ip_hbo)
{
    uint8_t a = (uint8_t)(ip_hbo >> 24);
    uint8_t b = (uint8_t)(ip_hbo >> 16);
    if (a == 0 || a == 127 || a >= 224 || (a == 169 && b == 254)) return false;
    if (a == 100 && (b & 0xC0) == 64) return false; /* CGNAT/tailnet range */
    return true;
}

static bool is_public_candidate(uint32_t ip)
{
    return (ip >> 24) != 10 && (ip >> 20) != 0xAC1 && (ip >> 16) != 0xC0A8;
}

static void send_call_me_maybe(const tc_peer_t *peer);

static void announce_endpoints(void)
{
    for (int i = 0; i < TC_MAX_PEERS; ++i) {
        if (s_tc.peers[i].active) send_call_me_maybe(&s_tc.peers[i]);
    }
}

/* Written only by tc_engine, sampled by the diagnostics task. */
static bool log_first_events(uint32_t *counter)
{
    return __atomic_add_fetch(counter, 1, __ATOMIC_RELAXED) <= 4;
}

static void send_stun_probe(uint32_t server_ipv4_nbo)
{
    if (s_tc.udp_sock < 0 || s_tc.stun_port == 0) return;

    uint8_t req[40];
    size_t pos = 0;
    req[pos++] = 0x00; req[pos++] = 0x01; /* Binding Request */
    req[pos++] = 0x00; req[pos++] = 20;   /* Attr length */
    req[pos++] = 0x21; req[pos++] = 0x12; req[pos++] = 0xA4; req[pos++] = 0x42;
    esp_fill_random(s_tc.stun_txid, 12);
    memcpy(req + pos, s_tc.stun_txid, 12);
    pos += 12;

    /* SOFTWARE="tailnode" */
    req[pos++] = 0x80; req[pos++] = 0x22;
    req[pos++] = 0x00; req[pos++] = 8;
    memcpy(req + pos, "tailnode", 8);
    pos += 8;

    /* FINGERPRINT */
    uint32_t fp = esp_crc32_le(0, req, pos) ^ STUN_FINGERPRINT_XOR;
    req[pos++] = 0x80; req[pos++] = 0x28;
    req[pos++] = 0x00; req[pos++] = 4;
    req[pos++] = (uint8_t)(fp >> 24);
    req[pos++] = (uint8_t)(fp >> 16);
    req[pos++] = (uint8_t)(fp >> 8);
    req[pos++] = (uint8_t)(fp & 0xFF);

    struct sockaddr_in dst = {};
    dst.sin_family = AF_INET;
    dst.sin_addr.s_addr = server_ipv4_nbo;
    dst.sin_port = htons(s_tc.stun_port);
    s_tc.stun_expires_ms = 0;
    if (sendto(s_tc.udp_sock, req, pos, 0, (struct sockaddr *)&dst, sizeof(dst)) == (ssize_t)pos) {
        s_tc.stun_server_nbo = server_ipv4_nbo;
        s_tc.stun_expires_ms = now_ms() + TC_PROBE_WINDOW_MS;
        if (log_first_events(&s_tc.stun_tx)) ESP_LOGI(TAG, "STUN request sent");
    }
}

static bool handle_stun_response(const uint8_t *data, size_t len, const struct sockaddr_in *from)
{
    if (len < 20) return false;
    uint16_t mtype = (uint16_t)((data[0] << 8) | data[1]);
    uint32_t magic = ((uint32_t)data[4] << 24) | ((uint32_t)data[5] << 16) |
                     ((uint32_t)data[6] << 8) | data[7];
    if (mtype != STUN_BINDING_RESPONSE || magic != STUN_MAGIC_COOKIE) {
        return false;
    }
    size_t attr_len = ((size_t)data[2] << 8) | data[3];
    if (from->sin_addr.s_addr != s_tc.stun_server_nbo || ntohs(from->sin_port) != s_tc.stun_port ||
        now_ms() >= s_tc.stun_expires_ms || attr_len != len - 20 || (attr_len & 3) ||
        memcmp(data + 8, s_tc.stun_txid, 12) != 0) {
        return true;
    }

    size_t pos = 20;
    while (pos + 4 <= len) {
        uint16_t atype = (uint16_t)((data[pos] << 8) | data[pos + 1]);
        uint16_t alen = (uint16_t)((data[pos + 2] << 8) | data[pos + 3]);
        pos += 4;
        if (pos + alen > len) break;
        if ((atype == STUN_ATTR_XOR_MAPPED_ADDRESS || atype == STUN_ATTR_MAPPED_ADDRESS) &&
            alen == 8 && data[pos + 1] == 0x01) {
            uint16_t xport = (uint16_t)((data[pos + 2] << 8) | data[pos + 3]);
            uint32_t xip = ((uint32_t)data[pos + 4] << 24) | ((uint32_t)data[pos + 5] << 16) |
                           ((uint32_t)data[pos + 6] << 8) | data[pos + 7];
            bool masked = atype == STUN_ATTR_XOR_MAPPED_ADDRESS;
            uint16_t port = masked ? xport ^ (uint16_t)(STUN_MAGIC_COOKIE >> 16) : xport;
            uint32_t ip = masked ? xip ^ STUN_MAGIC_COOKIE : xip;
            if (!port || !is_valid_underlay_ip4(ip)) return true;
            s_tc.stun_expires_ms = 0;
            s_tc.next_stun_ms = now_ms() + TC_STUN_REFRESH_MS;
            s_tc.stun_attempts = 0;
            if (log_first_events(&s_tc.stun_rx)) ESP_LOGI(TAG, "STUN mapping received");
            if (ip != s_tc.stun_pub_ip_hbo || port != s_tc.stun_pub_port) {
                s_tc.stun_pub_ip_hbo = ip;
                s_tc.stun_pub_port = port;
                announce_endpoints();
            }
            return true;
        }
        pos += (alen + 3U) & ~3U;
    }
    return true;
}

/* ============================================================================
 * DISCO (CallMeMaybe / Ping / Pong) & MEOW Handshake
 * ========================================================================== */
static int find_peer_by_node_key(const uint8_t pub[32])
{
    for (int i = 0; i < TC_MAX_PEERS; ++i) {
        if (s_tc.peers[i].active && memcmp(s_tc.peers[i].node_pub, pub, 32) == 0) {
            return i;
        }
    }
    return -1;
}

static int find_peer_by_disco_key(const uint8_t dpub[32])
{
    for (int i = 0; i < TC_MAX_PEERS; ++i) {
        if (s_tc.peers[i].active && memcmp(s_tc.peers[i].disco_pub, dpub, 32) == 0) {
            return i;
        }
    }
    return -1;
}

static bool send_disco_sealed(const tc_peer_t *peer, const uint8_t *plaintext, size_t pt_len,
                              bool via_derp, uint32_t udp_ip_hbo, uint16_t udp_port)
{
    if (pt_len > TC_LOCAL_CMM_BYTES) return false;
    uint8_t pkt[6 + 32 + NACL_BOX_NONCEBYTES + TC_LOCAL_CMM_BYTES + NACL_BOX_MACBYTES];
    uint8_t nonce[NACL_BOX_NONCEBYTES];
    esp_fill_random(nonce, sizeof(nonce));

    uint8_t shared[32];
    nacl_box_shared_get(shared, peer->disco_pub, s_tc.disco_priv);

    size_t pos = 0;
    memcpy(pkt + pos, kDiscoMagic, 6); pos += 6;
    memcpy(pkt + pos, s_tc.disco_pub, 32); pos += 32;
    memcpy(pkt + pos, nonce, NACL_BOX_NONCEBYTES); pos += NACL_BOX_NONCEBYTES;
    if (nacl_box_afternm(pkt + pos, plaintext, pt_len, nonce, shared) != 0) return false;
    pos += pt_len + NACL_BOX_MACBYTES;

    if (via_derp) {
        return tc_derp_send_packet(s_tc.derp, peer->node_pub, pkt, pos) == ESP_OK;
    } else if (s_tc.udp_sock >= 0 && udp_ip_hbo != 0 && udp_port != 0) {
        struct sockaddr_in dst = {};
        dst.sin_family = AF_INET;
        dst.sin_addr.s_addr = htonl(udp_ip_hbo);
        dst.sin_port = htons(udp_port);
        return sendto(s_tc.udp_sock, pkt, pos, 0, (struct sockaddr *)&dst, sizeof(dst)) == (ssize_t)pos;
    }
    return false;
}

static void append_ep4_mapped(uint8_t *buf, size_t *pos, uint32_t ip_hbo, uint16_t port)
{
    memset(buf + *pos, 0, 10); *pos += 10;
    buf[(*pos)++] = 0xFF;
    buf[(*pos)++] = 0xFF;
    buf[(*pos)++] = (uint8_t)(ip_hbo >> 24);
    buf[(*pos)++] = (uint8_t)(ip_hbo >> 16);
    buf[(*pos)++] = (uint8_t)(ip_hbo >> 8);
    buf[(*pos)++] = (uint8_t)(ip_hbo & 0xFF);
    buf[(*pos)++] = (uint8_t)(port >> 8);
    buf[(*pos)++] = (uint8_t)(port & 0xFF);
}

static void send_call_me_maybe(const tc_peer_t *peer)
{
    if (s_tc.udp_sock < 0 || !s_tc.derp_ready) return;
    uint8_t pt[TC_LOCAL_CMM_BYTES];
    size_t pos = 0;
    pt[pos++] = DISCO_MSG_CALL_ME_MAYBE;
    pt[pos++] = 0;

    const uint32_t lan_ip = ntohl(station_ipv4_info().ip.addr);
    if (is_valid_underlay_ip4(lan_ip)) {
        append_ep4_mapped(pt, &pos, lan_ip, TC_UDP_PORT);
    }
    /* Suppress our outer-NAT STUN WAN endpoint when both peers share the exact same
     * public IPv4 (same home/office WAN, e.g. across a double-NAT sub-router): many
     * routers mangle hairpinned UDP source IPs to the LAN gateway IP, poisoning
     * magicsock's direct endpoint selection. Also wait briefly on initial MEOW for
     * the peer's CallMeMaybe so we can detect same-WAN before advertising STUN. */
    bool same_wan = peer->same_wan_ip ||
                    (peer->peer_pub_ip_hbo != 0 && s_tc.stun_pub_ip_hbo != 0 &&
                     peer->peer_pub_ip_hbo == s_tc.stun_pub_ip_hbo);
    bool can_adv_stun = !same_wan &&
                        (peer->peer_pub_ip_hbo != 0 || now_ms() >= peer->allow_stun_adv_ms);
    if (can_adv_stun && s_tc.stun_pub_ip_hbo != 0 && s_tc.stun_pub_port != 0 &&
        (s_tc.stun_pub_ip_hbo != lan_ip || s_tc.stun_pub_port != TC_UDP_PORT)) {
        append_ep4_mapped(pt, &pos, s_tc.stun_pub_ip_hbo, s_tc.stun_pub_port);
    }
    const uint32_t leased_ip = s_tc.portmap.public_ipv4_hbo;
    const uint16_t leased_port = s_tc.portmap.public_port;
    if (leased_ip && leased_port && is_valid_underlay_ip4(leased_ip) &&
        (leased_ip != lan_ip || leased_port != TC_UDP_PORT) &&
        (leased_ip != s_tc.stun_pub_ip_hbo || leased_port != s_tc.stun_pub_port)) {
        append_ep4_mapped(pt, &pos, leased_ip, leased_port);
    }
    if (pos > 2 && send_disco_sealed(peer, pt, pos, true, 0, 0) && log_first_events(&s_tc.cmm_tx)) {
        ESP_LOGI(TAG, "DISCO CMM sent with %u endpoints", (unsigned)((pos - 2) / 18));
    }
}

static void send_disco_ping_udp(tc_peer_t *peer, uint32_t ip_hbo, uint16_t port)
{
    uint64_t now = now_ms();
    tc_probe_t *slot = NULL;
    for (size_t i = 0; i < sizeof(peer->probes) / sizeof(peer->probes[0]); ++i) {
        tc_probe_t *probe = &peer->probes[i];
        if (probe->expires_ms <= now) {
            if (!slot) slot = probe;
        } else if (probe->ep.ip_hbo == ip_hbo && probe->ep.port == port) {
            return;
        }
    }
    if (!slot || s_tc.udp_sock < 0) return;
    uint8_t pt[46];
    pt[0] = DISCO_MSG_PING;
    pt[1] = 0;
    esp_fill_random(pt + 2, 12);
    memcpy(pt + 14, s_tc.node_pub, 32);
    if (!send_disco_sealed(peer, pt, sizeof(pt), false, ip_hbo, port)) return;
    slot->ep = (tc_ep4_t){ .ip_hbo = ip_hbo, .port = port };
    memcpy(slot->txid, pt + 2, sizeof(slot->txid));
    slot->expires_ms = now + TC_PROBE_WINDOW_MS;
    slot->awaiting_pong = true;
    if (log_first_events(&s_tc.ping_tx)) ESP_LOGI(TAG, "DISCO UDP Ping sent");
}

static void send_disco_pong(const tc_peer_t *peer, const uint8_t txid[12],
                            bool via_derp, uint32_t src_ip_hbo, uint16_t src_port)
{
    uint8_t pt[32];
    pt[0] = DISCO_MSG_PONG;
    pt[1] = 0;
    memcpy(pt + 2, txid, 12);
    size_t pos = 14;
    append_ep4_mapped(pt, &pos, src_ip_hbo, src_port);
    send_disco_sealed(peer, pt, sizeof(pt), via_derp, src_ip_hbo, src_port);
}

static void promote_direct_endpoint(tc_peer_t *peer, uint32_t ip_hbo, uint16_t port)
{
    if (!s_tc.wg_netif || !is_valid_underlay_ip4(ip_hbo) || port == 0) {
        return;
    }
    bool changed = (!peer->direct_ok || peer->direct_ip_hbo != ip_hbo || peer->direct_port != port);
    uint64_t now = now_ms();
    /* Promote immediately: caller verified a cryptographically authenticated DISCO Pong
     * matching our fresh challenge txid, proving the new NAT tuple is live right now. */
    ip_addr_t ep;
    IP_SET_TYPE_VAL(ep, IPADDR_TYPE_V4);
    ip4_addr_set_u32(ip_2_ip4(&ep), htonl(ip_hbo));
    if (wireguardif_set_endpoint(s_tc.wg_netif, peer->wg_peer_idx, &ep, port) != ERR_OK) return;
    peer->direct_ip_hbo = ip_hbo;
    peer->direct_port = port;
    peer->last_direct_rx_ms = now;
    peer->last_disco_tx_ms = now;
    peer->direct_ok = true;

    if (changed) {
        ESP_LOGI(TAG, "Peer upgraded to P2P UDP direct: %u.%u.%u.%u:%u",
                 (unsigned)((ip_hbo >> 24) & 0xFF), (unsigned)((ip_hbo >> 16) & 0xFF),
                 (unsigned)((ip_hbo >> 8) & 0xFF), (unsigned)(ip_hbo & 0xFF), (unsigned)port);
    }
}

static void reset_direct_path(tc_peer_t *peer)
{
    ip_addr_t any;
    ip_addr_set_any(false, &any);
    wireguardif_set_endpoint(s_tc.wg_netif, peer->wg_peer_idx, &any, 0);
    peer->direct_ok = false;
    peer->direct_ip_hbo = 0;
    peer->direct_port = 0;
    peer->last_direct_rx_ms = 0;
    peer->last_disco_tx_ms = 0;
    memset(peer->probes, 0, sizeof(peer->probes));
    peer->next_reverse_ms = 0;
    peer->next_probe_ms = 0;
    peer->next_cmm_ms = 0;
    peer->probe_rounds = TC_DISCOVERY_ATTEMPTS;
}

static void handle_meow_packet(const uint8_t src_key[32], const uint8_t *data, size_t len)
{
    /* Format: "meow"(4) + 0x01(1) + clientNodePub(32) + clientDiscoPub(32) [+ instanceID(8)] */
    if (len < 69 || data[4] != MEOW_TYPE_PING) {
        return;
    }
    const uint8_t *client_node = data + 5;
    const uint8_t *client_disco = data + 37;
    uint8_t inst[8] = {0};
    if (len >= 77) {
        memcpy(inst, data + 69, 8);
    }
    if (memcmp(client_node, src_key, 32) != 0) {
        ESP_LOGW(TAG, "MEOW node key mismatch with DERP sender");
        return;
    }

    int idx = find_peer_by_node_key(client_node);
    if (idx >= 0) {
        tc_peer_t *p = &s_tc.peers[idx];
        if (memcmp(p->disco_pub, client_disco, 32) != 0 || memcmp(p->instance_id, inst, 8) != 0) {
            memcpy(p->disco_pub, client_disco, 32);
            memcpy(p->instance_id, inst, 8);
            reset_direct_path(p);
            p->endpoint_count = 0;
            p->probe_rounds = 0;
            p->peer_pub_ip_hbo = 0;
            p->same_wan_ip = false;
            p->allow_stun_adv_ms = now_ms() + 1800;
            ESP_LOGI(TAG, "Client restarted; reset WireGuard path to DERP");
        }
    } else {
        /* Allocate slot (evict slot 0 if full). */
        for (int i = 0; i < TC_MAX_PEERS; ++i) {
            if (!s_tc.peers[i].active) {
                idx = i;
                break;
            }
        }
        if (idx < 0) {
            idx = 0;
            wireguardif_remove_peer(s_tc.wg_netif, s_tc.peers[0].wg_peer_idx);
            memset(&s_tc.peers[0], 0, sizeof(s_tc.peers[0]));
        }

        tc_peer_t *p = &s_tc.peers[idx];
        memset(p, 0, sizeof(*p));
        memcpy(p->node_pub, client_node, 32);
        memcpy(p->disco_pub, client_disco, 32);
        memcpy(p->instance_id, inst, 8);
        tc_addr_for_key(client_node, p->ip6);

        char peer_pub_b64[64];
        tc_base64_std_encode(client_node, 32, peer_pub_b64, sizeof(peer_pub_b64));

        struct wireguardif_peer wg_peer;
        wireguardif_peer_init(&wg_peer);
        wg_peer.public_key = peer_pub_b64;
        wg_peer.preshared_key = s_tc.psk;
        wg_peer.keep_alive = 15;
        ip_addr_set_any(false, &wg_peer.endpoint_ip);
        wg_peer.endport_port = 0;
#if LWIP_IPV6
        IP_SET_TYPE_VAL(wg_peer.allowed_ip, IPADDR_TYPE_V6);
        IP_SET_TYPE_VAL(wg_peer.allowed_mask, IPADDR_TYPE_V6);
        memcpy(ip_2_ip6(&wg_peer.allowed_ip)->addr, p->ip6, 16);
        memset(ip_2_ip6(&wg_peer.allowed_mask)->addr, 0xFF, 16);
#endif
        u8_t wg_idx = WIREGUARDIF_INVALID_INDEX;
        err_t err = wireguardif_add_peer(s_tc.wg_netif, &wg_peer, &wg_idx);
        if (err != ERR_OK || wg_idx == WIREGUARDIF_INVALID_INDEX) {
            ESP_LOGE(TAG, "wireguardif_add_peer failed: %d", err);
            return;
        }
        p->wg_peer_idx = wg_idx;
        p->allow_stun_adv_ms = now_ms() + 1800;
        p->active = true;

        char ip6_str[48];
        tc_format_ipv6(p->ip6, ip6_str, sizeof(ip6_str));
        ESP_LOGI(TAG, "MEOW accepted client slot=%d wg_idx=%u ip6=[%s]", idx, wg_idx, ip6_str);
    }

    /* Send MEOW PONG ("meowed") back over DERP. */
    uint8_t meowed[5] = { 'm', 'e', 'o', 'w', MEOW_TYPE_PONG };
    tc_derp_send_packet(s_tc.derp, client_node, meowed, sizeof(meowed));

    /* Advertise our LAN + portmap UDP endpoints immediately; STUN public IP follows
     * once peer's CMM confirms different WAN or after allow_stun_adv_ms. */
    send_call_me_maybe(&s_tc.peers[idx]);
    s_tc.peers[idx].next_cmm_ms = now_ms() + 2000;
}

static void probe_candidates(tc_peer_t *peer, uint64_t now)
{
    if (!peer->probe_rounds || now < peer->next_probe_ms) return;
    peer->next_probe_ms = now + TC_PROBE_WINDOW_MS + 400;
    --peer->probe_rounds;
    for (int i = 0; i < peer->endpoint_count; ++i) {
        send_disco_ping_udp(peer, peer->endpoints[i].ip_hbo, peer->endpoints[i].port);
    }
}

static void receive_candidates(tc_peer_t *peer, const uint8_t *ep, size_t len)
{
    static const uint8_t mapped[12] = { [10] = 0xff, [11] = 0xff };
    unsigned valid = 0, public_count = 0;
    uint32_t prev_pub = peer->peer_pub_ip_hbo;
    uint32_t first_pub = 0;
    bool found_same_wan = false;
    for (size_t i = 0; i < len; i += 18) {
        const uint8_t *e = ep + i;
        if (memcmp(e, mapped, sizeof(mapped)) != 0) continue;
        uint32_t ip = ((uint32_t)e[12] << 24) | ((uint32_t)e[13] << 16) |
                      ((uint32_t)e[14] << 8) | e[15];
        uint16_t port = ((uint16_t)e[16] << 8) | e[17];
        if (!port || !is_valid_underlay_ip4(ip)) continue;
        if (is_public_candidate(ip)) {
            if (!first_pub) first_pub = ip;
            if (s_tc.stun_pub_ip_hbo != 0 && ip == s_tc.stun_pub_ip_hbo) {
                found_same_wan = true;
            }
        }
    }
    if (first_pub) {
        peer->peer_pub_ip_hbo = first_pub;
    }
    peer->same_wan_ip = found_same_wan;

    peer->endpoint_count = 0;
    /* Reserve the bounded slots for public endpoints first, even when the
     * client advertises a long list of local adapters before them. */
    for (int pass = 0; pass < 2; ++pass) {
        for (size_t i = 0; i < len; i += 18) {
            const uint8_t *e = ep + i;
            if (memcmp(e, mapped, sizeof(mapped)) != 0) continue;
            uint32_t ip = ((uint32_t)e[12] << 24) | ((uint32_t)e[13] << 16) |
                          ((uint32_t)e[14] << 8) | e[15];
            uint16_t port = ((uint16_t)e[16] << 8) | e[17];
            if (!port || !is_valid_underlay_ip4(ip)) continue;
            bool public_ip = is_public_candidate(ip);
            /* Skip hairpinning off our own outer NAT public IP. */
            if (public_ip && s_tc.stun_pub_ip_hbo != 0 && ip == s_tc.stun_pub_ip_hbo) continue;
            if (!pass) { ++valid; public_count += public_ip; }
            if (public_ip != (pass == 0) || peer->endpoint_count >= TC_MAX_PEER_EPS) continue;
            int j = 0;
            while (j < peer->endpoint_count && (peer->endpoints[j].ip_hbo != ip || peer->endpoints[j].port != port)) ++j;
            if (j == peer->endpoint_count) peer->endpoints[peer->endpoint_count++] = (tc_ep4_t){ip, port};
        }
    }
    if (log_first_events(&s_tc.cmm_rx)) ESP_LOGI(TAG, "DISCO CMM received endpoints=%u public=%u same_wan=%d", valid, public_count, (int)peer->same_wan_ip);
    /* As soon as we confirm the peer is on a DIFFERENT WAN IP, advertise our STUN public IP immediately. */
    if (!peer->same_wan_ip && peer->peer_pub_ip_hbo != 0 && prev_pub == 0) {
        send_call_me_maybe(peer);
        peer->next_cmm_ms = now_ms() + TC_DISCOVERY_REFRESH_MS;
    }
    if (!peer->direct_ok && peer->endpoint_count) {
        peer->probe_rounds = TC_DISCOVERY_ATTEMPTS;
        probe_candidates(peer, now_ms());
    }
}

static void handle_disco_packet(uint8_t *data, size_t len,
                                bool via_derp, uint32_t src_ip_hbo, uint16_t src_port)
{
    if (!via_derp) __atomic_add_fetch(&s_tc.disco_udp_header, 1, __ATOMIC_RELAXED);
    if (len < 62 + NACL_BOX_MACBYTES) return;
    const uint8_t *sender_disco = data + 6;
    const uint8_t *nonce = data + 38;
    const uint8_t *ct = data + 62;
    size_t ct_len = len - 62;

    int peer_idx = find_peer_by_disco_key(sender_disco);
    if (peer_idx < 0) {
        if (!via_derp) __atomic_add_fetch(&s_tc.disco_udp_unknown, 1, __ATOMIC_RELAXED);
        return;
    }
    tc_peer_t *peer = &s_tc.peers[peer_idx];

    size_t pt_len = ct_len - NACL_BOX_MACBYTES;
    if (pt_len < 2 || pt_len > 4096) return;
    /* The engine owns this packet. secretbox_open authenticates first, then
     * XORs the ciphertext payload with the keystream at the same address. */
    uint8_t *pt = data + 62 + NACL_BOX_MACBYTES;

    uint8_t shared[32];
    nacl_box_shared_get(shared, sender_disco, s_tc.disco_priv);
    if (nacl_box_open_afternm(pt, ct, ct_len, nonce, shared) != 0) {
        if (!via_derp) __atomic_add_fetch(&s_tc.disco_udp_auth_fail, 1, __ATOMIC_RELAXED);
        return;
    }

    uint8_t mtype = pt[0];
    if (pt[1] != 0) return;
    uint64_t now = now_ms();
    if (mtype == DISCO_MSG_PING && pt_len >= 14) {
        if (!via_derp && log_first_events(&s_tc.ping_rx)) ESP_LOGI(TAG, "DISCO UDP Ping received");
        if (!via_derp && peer->direct_ok && peer->direct_ip_hbo == src_ip_hbo && peer->direct_port == src_port) {
            peer->last_direct_rx_ms = now;
        }
        send_disco_pong(peer, pt + 2, via_derp, src_ip_hbo, src_port);
        if (!via_derp && is_valid_underlay_ip4(src_ip_hbo) && src_port != 0) {
            if (now >= peer->next_reverse_ms && (!peer->direct_ok || peer->direct_ip_hbo != src_ip_hbo || peer->direct_port != src_port)) {
                peer->next_reverse_ms = now + TC_PROBE_WINDOW_MS;
                send_disco_ping_udp(peer, src_ip_hbo, src_port);
            }
        }
    } else if (mtype == DISCO_MSG_PONG && !via_derp && pt_len >= 32) {
        for (size_t i = 0; i < sizeof(peer->probes) / sizeof(peer->probes[0]); ++i) {
            tc_probe_t *p = &peer->probes[i];
            if (!p->awaiting_pong || now >= p->expires_ms ||
                memcmp(pt + 2, p->txid, sizeof(p->txid)) != 0) continue;
            p->awaiting_pong = false;
            if (log_first_events(&s_tc.pong_rx)) ESP_LOGI(TAG, "DISCO matched UDP Pong");
            /* An authenticated reply proves the probed destination received our Ping.
             * A NAT can send the reply from a different tuple. */
            promote_direct_endpoint(peer, p->ep.ip_hbo, p->ep.port);
            break;
        }
    } else if (mtype == DISCO_MSG_CALL_ME_MAYBE && via_derp && (pt_len - 2) % 18 == 0) {
        receive_candidates(peer, pt + 2, pt_len - 2);
    }
}

static void deliver_wg_packet(const uint8_t *data, size_t len,
                              bool via_derp, uint32_t src_ip_hbo, uint16_t src_port)
{
    if (!s_tc.wg_netif || !s_tc.wg_netif->state || len < 4) return;
    struct pbuf *p = pbuf_alloc(PBUF_RAW, (u16_t)len, PBUF_RAM);
    if (!p) return;
    pbuf_take(p, data, (u16_t)len);

    ip_addr_t addr;
    if (via_derp) {
        ip_addr_set_any(false, &addr);
        src_port = 0;
    } else {
        IP_SET_TYPE_VAL(addr, IPADDR_TYPE_V4);
        ip4_addr_set_u32(ip_2_ip4(&addr), htonl(src_ip_hbo));
        /* Active direct WireGuard traffic proves the UDP path is alive even if a
         * background DISCO heartbeat collided with a burst. */
        uint64_t now = now_ms();
        for (int i = 0; i < TC_MAX_PEERS; ++i) {
            tc_peer_t *peer = &s_tc.peers[i];
            if (peer->active && peer->direct_ok &&
                peer->direct_ip_hbo == src_ip_hbo && peer->direct_port == src_port) {
                peer->last_direct_rx_ms = now;
                break;
            }
        }
    }
    wireguardif_network_rx(s_tc.wg_netif->state, NULL, p, &addr, src_port);
}

static void on_derp_recv_cb(const uint8_t src_pubkey[32],
                            const uint8_t *payload, size_t payload_len, void *ctx)
{
    (void)ctx;
    if (!s_tc.derp_rx_queue || !payload || payload_len == 0) return;
    uint8_t *copy = (uint8_t *)malloc(payload_len);
    if (!copy) return;
    memcpy(copy, payload, payload_len);
    tc_derp_rx_msg_t msg;
    memcpy(msg.src_pubkey, src_pubkey, 32);
    msg.data = copy;
    msg.len = payload_len;
    if (xQueueSend(s_tc.derp_rx_queue, &msg, 0) != pdTRUE) {
        free(copy);
    }
}

static void on_derp_state_cb(bool connected, void *ctx)
{
    (void)ctx;
    s_tc.derp_ready = connected;
    if (connected) {
        s_tc.derp_reconnected = true;
    }
    if (connected && s_tc.wg_ready && !s_tc.ready_cb_fired) {
        s_tc.ready_cb_fired = true;
        if (s_tc.on_ready) {
            s_tc.on_ready(s_tc.invite, s_tc.self_ip6_str, s_tc.on_ready_ctx);
        }
    }
}

/* ============================================================================
 * Main Tailcat Engine Task
 * ========================================================================== */
static int open_underlay_socket(void)
{
    int fd = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    if (fd < 0) {
        ESP_LOGW(TAG, "UDP socket unavailable: errno=%d", errno);
        return -1;
    }
    struct sockaddr_in addr = {};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_ANY);
    addr.sin_port = htons(TC_UDP_PORT);
    int flags = fcntl(fd, F_GETFL, 0);
    if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) < 0 ||
        bind(fd, (struct sockaddr *)&addr, sizeof(addr)) < 0) {
        ESP_LOGW(TAG, "UDP setup on port %d failed: errno=%d", TC_UDP_PORT, errno);
        close(fd);
        return -1;
    }
    return fd;
}

static void tc_engine_task(void *arg)
{
    (void)arg;
    load_or_create_keys();
    ESP_LOGI(TAG, "Tailcat IPv6: [%s]", s_tc.self_ip6_str);

    sync_sntp_time();

    if (init_wg_interface() != ESP_OK) {
        ESP_LOGE(TAG, "WireGuard interface init failed");
        vTaskDelete(NULL);
        return;
    }

    /* Create single UDP socket bound to TC_UDP_PORT for STUN + DISCO + direct WG. */
    s_tc.udp_sock = open_underlay_socket();
    uint64_t next_bind_ms = now_ms() + TC_DISCOVERY_REFRESH_MS;

    tc_derp_config_t dcfg = {
        .host = s_tc.derp_host,
        .ipv4_nbo = s_tc.derp_ipv4_nbo,
        .port = s_tc.derp_port,
        .verify_cert = s_tc.verify_cert,
        .on_recv = on_derp_recv_cb,
        .on_state = on_derp_state_cb,
        .cb_ctx = NULL,
    };
    memcpy(dcfg.node_priv, s_tc.node_priv, 32);
    memcpy(dcfg.node_pub, s_tc.node_pub, 32);
    uint64_t next_derp_start_ms = 0;

    uint64_t last_wg_periodic = now_ms();
    uint64_t last_active_ms = last_wg_periodic;
    uint32_t last_stun_server_ipv4 = 0;
    static uint8_t udp_buf[1600]; /* Single engine task; leave stack for crypto. */

    while (!s_tc.stop_requested) {
        bool net_changed = __atomic_exchange_n(&s_tc.net_changed, 0, __ATOMIC_ACQ_REL);
        if (net_changed) {
            next_derp_start_ms = 0;
            tc_derp_force_reconnect(s_tc.derp);
            s_tc.stun_pub_ip_hbo = 0;
            s_tc.stun_pub_port = 0;
            s_tc.stun_server_nbo = 0;
            /* An identical private address on a different AP does not imply the same lease. */
            tc_portmap_stop(&s_tc.portmap, now_ms(), 0, 0);
            __atomic_store_n(&s_tc.portmap_status, tc_portmap_status(&s_tc.portmap), __ATOMIC_RELEASE);
        }
        if (net_changed || s_tc.derp_reconnected) {
            s_tc.derp_reconnected = false;
            s_tc.stun_expires_ms = 0;
            s_tc.next_stun_ms = 0;
            s_tc.stun_attempts = 0;
            for (int i = 0; i < TC_MAX_PEERS; ++i) {
                tc_peer_t *peer = &s_tc.peers[i];
                if (!peer->active) continue;
                if (net_changed) {
                    reset_direct_path(peer);
                    peer->peer_pub_ip_hbo = 0;
                    peer->same_wan_ip = false;
                    peer->allow_stun_adv_ms = now_ms() + 1800;
                } else {
                    peer->next_cmm_ms = 0;
                    peer->probe_rounds = TC_DISCOVERY_ATTEMPTS;
                }
            }
        }
        if (!s_tc.derp && now_ms() >= next_derp_start_ms) {
            s_tc.derp = tc_derp_start(&dcfg);
            if (!s_tc.derp) {
                s_tc.derp_ready = false;
                next_derp_start_ms = now_ms() + TC_DERP_START_RETRY_MS;
                ESP_LOGE(TAG, "DERP client creation failed, retrying in %d ms", TC_DERP_START_RETRY_MS);
            }
        }

        /* 1. Drain DERP RX queue (MEOW, DISCO, WG over DERP). */
        tc_derp_rx_msg_t dmsg;
        for (int i = 0; i < 16; ++i) {
            if (xQueueReceive(s_tc.derp_rx_queue, &dmsg, 0) != pdTRUE) {
                break;
            }
            last_active_ms = now_ms();
            s_tc.derp_rx_cnt++;
            if (dmsg.len >= 4 && memcmp(dmsg.data, kMeowMagic, 4) == 0) {
                s_tc.meow_rx_cnt++;
                handle_meow_packet(dmsg.src_pubkey, dmsg.data, dmsg.len);
            } else if (dmsg.len >= 6 && memcmp(dmsg.data, kDiscoMagic, 6) == 0) {
                handle_disco_packet(dmsg.data, dmsg.len, true, 0, 0);
            } else if (dmsg.len >= 4) {
                deliver_wg_packet(dmsg.data, dmsg.len, true, 0, 0);
            }
            free(dmsg.data);
        }

        /* 2. Poll UDP socket (STUN, DISCO, direct WG). */
        if (s_tc.udp_sock >= 0) {
            fd_set rfds;
            FD_ZERO(&rfds);
            FD_SET(s_tc.udp_sock, &rfds);
            int wait_us = uxQueueMessagesWaiting(s_tc.derp_rx_queue) > 0 ? 0 :
                          ((now_ms() - last_active_ms < 2000) ? 1000 : 20000);
            struct timeval tv = { .tv_sec = 0, .tv_usec = wait_us };
            if (select(s_tc.udp_sock + 1, &rfds, NULL, NULL, &tv) > 0) {
                for (int burst = 0; burst < 12; ++burst) {
                    struct sockaddr_in from = {};
                    socklen_t from_len = sizeof(from);
                    ssize_t n = recvfrom(s_tc.udp_sock, udp_buf, sizeof(udp_buf), 0,
                                         (struct sockaddr *)&from, &from_len);
                    if (n <= 0) break;
                    last_active_ms = now_ms();
                    uint32_t src_ip = ntohl(from.sin_addr.s_addr);
                    uint16_t src_port = ntohs(from.sin_port);
                    if ((size_t)n >= 20 && udp_buf[0] == 0x01 && udp_buf[1] == 0x01 &&
                        handle_stun_response(udp_buf, (size_t)n, &from)) {
                        continue;
                    }
                    if ((size_t)n >= 6 && memcmp(udp_buf, kDiscoMagic, 6) == 0) {
                        handle_disco_packet(udp_buf, (size_t)n, false, src_ip, src_port);
                    } else if ((size_t)n >= 4 && udp_buf[0] >= 1 && udp_buf[0] <= 4) {
                        deliver_wg_packet(udp_buf, (size_t)n, false, src_ip, src_port);
                    }
                }
            }
        } else {
            vTaskDelay(pdMS_TO_TICKS(20));
        }

        /* 3. Periodic WireGuard maintenance (400ms). */
        uint64_t t = now_ms();
        if (t - last_wg_periodic >= 400) {
            last_wg_periodic = t;
            wireguardif_periodic(s_tc.wg_netif);
            esp_netif_ip_info_t station = station_ipv4_info();
            tc_portmap_mode_t mode = s_tc.udp_sock >= 0 ? s_tc.portmap_mode : TC_PORTMAP_OFF;
            bool endpoint_changed = tc_portmap_tick(&s_tc.portmap, t, station.ip.addr,
                                                   station.gw.addr, TC_UDP_PORT, mode);
            __atomic_store_n(&s_tc.portmap_status, tc_portmap_status(&s_tc.portmap), __ATOMIC_RELEASE);
            if (endpoint_changed) announce_endpoints();

            /* Keep direct paths alive or fall back to DERP if stale. */
            for (int i = 0; i < TC_MAX_PEERS; ++i) {
                tc_peer_t *p = &s_tc.peers[i];
                if (!p->active || s_tc.udp_sock < 0) continue;
                if (!p->direct_ok) {
                    if (t >= p->next_cmm_ms) {
                        send_call_me_maybe(p);
                        p->next_cmm_ms = t + TC_DISCOVERY_REFRESH_MS;
                        p->probe_rounds = TC_DISCOVERY_ATTEMPTS;
                    }
                    probe_candidates(p, t);
                } else if (t - p->last_direct_rx_ms > TC_DIRECT_STALE_MS) {
                    ESP_LOGW(TAG, "Direct UDP path stale, falling back to DERP");
                    reset_direct_path(p);
                } else if (t - p->last_disco_tx_ms >= TC_DISCO_HEARTBEAT_MS) {
                    p->last_disco_tx_ms = t;
                    send_disco_ping_udp(p, p->direct_ip_hbo, p->direct_port);
                }
            }
        }

        /* 4. Probe the DERP host once its IPv4 address is known, then refresh. */
        uint32_t stun_server_ipv4 = tc_derp_remote_ipv4(s_tc.derp);
        if (s_tc.udp_sock < 0 && t >= next_bind_ms) {
            s_tc.udp_sock = open_underlay_socket();
            next_bind_ms = t + TC_DISCOVERY_REFRESH_MS;
        }
        if (stun_server_ipv4 != last_stun_server_ipv4) {
            last_stun_server_ipv4 = stun_server_ipv4;
            s_tc.stun_expires_ms = 0;
            s_tc.next_stun_ms = 0;
            s_tc.stun_attempts = 0;
        }
        if (s_tc.udp_sock >= 0 && s_tc.stun_port && stun_server_ipv4 && t >= s_tc.next_stun_ms) {
            send_stun_probe(stun_server_ipv4);
            if (++s_tc.stun_attempts >= TC_DISCOVERY_ATTEMPTS) {
                s_tc.stun_attempts = 0;
                s_tc.next_stun_ms = t + TC_STUN_REFRESH_MS;
            } else {
                s_tc.next_stun_ms = t + TC_PROBE_WINDOW_MS;
            }
        }
    }

    esp_netif_ip_info_t station = station_ipv4_info();
    tc_portmap_stop(&s_tc.portmap, now_ms(), station.ip.addr, station.gw.addr);
    if (s_tc.derp) {
        tc_derp_stop(s_tc.derp);
        s_tc.derp = NULL;
    }
    if (s_tc.udp_sock >= 0) {
        close(s_tc.udp_sock);
        s_tc.udp_sock = -1;
    }
    nacl_box_shared_cache_wipe();
    s_tc.task = NULL;
    vTaskDelete(NULL);
}

/* ============================================================================
 * Public API
 * ========================================================================== */
void tailcat_esp_config_default(tailcat_esp_config_t *cfg)
{
    if (!cfg) return;
    memset(cfg, 0, sizeof(*cfg));
#ifdef CONFIG_DAPLINK_TAILCAT_DERP_HOST
    cfg->derp_host = CONFIG_DAPLINK_TAILCAT_DERP_HOST;
#else
    cfg->derp_host = "tc304a.ipn.dev";
#endif
#ifdef CONFIG_DAPLINK_TAILCAT_DERP_PORT
    cfg->derp_port = CONFIG_DAPLINK_TAILCAT_DERP_PORT;
#else
    cfg->derp_port = 443;
#endif
#ifdef CONFIG_DAPLINK_TAILCAT_STUN_PORT
    cfg->stun_port = CONFIG_DAPLINK_TAILCAT_STUN_PORT;
#else
    cfg->stun_port = 3478;
#endif
#ifdef CONFIG_DAPLINK_TAILCAT_VERIFY_CERT
    cfg->verify_cert = true;
#else
    cfg->verify_cert = false;
#endif
#ifdef CONFIG_DAPLINK_TAILCAT_SNTP_SERVER
    cfg->sntp_server = CONFIG_DAPLINK_TAILCAT_SNTP_SERVER;
#else
    cfg->sntp_server = "ntp.aliyun.com";
#endif
    cfg->persist_keys_nvs = true;
    cfg->portmap_mode = TC_PORTMAP_DISCOVER;
}

static esp_err_t normalize_pair_key(const char *key, char out[sizeof(s_tc.pair_key)])
{
    if (!key) key = "";
    key += strspn(key, " \t\r\n");
    size_t n = strlen(key);
    while (n && strchr(" \t\r\n", key[n - 1])) --n;
    if (n >= sizeof(s_tc.pair_key)) return ESP_ERR_INVALID_SIZE;
    if (memchr(key, '\r', n) || memchr(key, '\n', n)) return ESP_ERR_INVALID_ARG;
    memcpy(out, key, n);
    out[n] = '\0';
    return ESP_OK;
}

esp_err_t tailcat_esp_prepare_invite(const tailcat_esp_config_t *cfg)
{
    tailcat_esp_config_t local_cfg;
    if (cfg) {
        local_cfg = *cfg;
    } else {
        tailcat_esp_config_default(&local_cfg);
    }
    esp_err_t err = normalize_pair_key(local_cfg.pair_key, s_tc.pair_key);
    if (err != ESP_OK) return err;
    strncpy(s_tc.derp_host, local_cfg.derp_host ? local_cfg.derp_host : "tc304a.ipn.dev",
            sizeof(s_tc.derp_host) - 1);
    s_tc.derp_host[sizeof(s_tc.derp_host) - 1] = '\0';
    s_tc.derp_port = local_cfg.derp_port ? local_cfg.derp_port : 443;
    s_tc.stun_port = local_cfg.stun_port;
    s_tc.verify_cert = local_cfg.verify_cert;
    s_tc.persist_keys_nvs = local_cfg.persist_keys_nvs;
    load_or_create_keys();
    return ESP_OK;
}

esp_err_t tailcat_esp_start(const tailcat_esp_config_t *cfg)
{
    char pair_key[sizeof(s_tc.pair_key)] = {0};
    esp_err_t err = normalize_pair_key(cfg ? cfg->pair_key : NULL, pair_key);
    if (err != ESP_OK) return err;
    if (s_tc.started) {
        return ESP_OK;
    }
    tailcat_esp_config_t local_cfg;
    if (cfg) {
        local_cfg = *cfg;
    } else {
        tailcat_esp_config_default(&local_cfg);
    }

    uint8_t cached_priv[32];
    uint8_t cached_psk[32];
    bool reuse_pair_keys = (pair_key[0] != '\0' &&
                            strcmp(s_tc.pair_key, pair_key) == 0 &&
                            s_tc.invite[0] != '\0');
    if (reuse_pair_keys) {
        memcpy(cached_priv, s_tc.node_priv, 32);
        memcpy(cached_psk, s_tc.psk, 32);
    }

    memset(&s_tc, 0, sizeof(s_tc));
    if (reuse_pair_keys) {
        memcpy(s_tc.node_priv, cached_priv, 32);
        memcpy(s_tc.psk, cached_psk, 32);
        s_tc.keys_preloaded = true;
    }
    memset(cached_priv, 0, sizeof(cached_priv));
    memset(cached_psk, 0, sizeof(cached_psk));
    s_tc.udp_sock = -1;
    tc_portmap_init(&s_tc.portmap);
    s_tc.portmap_mode = local_cfg.portmap_mode;
    s_tc.derp_ipv4_nbo = local_cfg.derp_ipv4_nbo;
    strncpy(s_tc.derp_host, local_cfg.derp_host ? local_cfg.derp_host : "tc304a.ipn.dev",
            sizeof(s_tc.derp_host) - 1);
    s_tc.derp_port = local_cfg.derp_port ? local_cfg.derp_port : 443;
    s_tc.stun_port = local_cfg.stun_port;
    s_tc.verify_cert = local_cfg.verify_cert;
    if (local_cfg.sntp_server) {
        strncpy(s_tc.sntp_server, local_cfg.sntp_server, sizeof(s_tc.sntp_server) - 1);
    }
    memcpy(s_tc.pair_key, pair_key, sizeof(pair_key));
    s_tc.persist_keys_nvs = local_cfg.persist_keys_nvs;
    s_tc.on_ready = local_cfg.on_ready;
    s_tc.on_ready_ctx = local_cfg.on_ready_ctx;

    s_tc.derp_rx_queue = xQueueCreate(TC_DERP_RX_QUEUE_DEPTH, sizeof(tc_derp_rx_msg_t));
    if (!s_tc.derp_rx_queue) {
        return ESP_ERR_NO_MEM;
    }

    s_tc.started = true;
    if (xTaskCreatePinnedToCore(tc_engine_task, "tc_engine", 8192, NULL, 5, &s_tc.task, 0) != pdPASS) {
        vQueueDelete(s_tc.derp_rx_queue);
        s_tc.derp_rx_queue = NULL;
        s_tc.started = false;
        return ESP_ERR_NO_MEM;
    }
    return ESP_OK;
}

void tailcat_esp_stop(void)
{
    if (!s_tc.started) return;
    s_tc.stop_requested = true;
    s_tc.started = false;
}

void tailcat_esp_notify_net_change(bool connected)
{
    (void)connected;
    if (!s_tc.started) return;
    __atomic_store_n(&s_tc.net_changed, 1, __ATOMIC_RELEASE);
}

bool tailcat_esp_is_ready(void)
{
    return s_tc.wg_ready && s_tc.derp_ready;
}

bool tailcat_esp_has_direct_peer(void)
{
    for (int i = 0; i < TC_MAX_PEERS; ++i) {
        if (s_tc.peers[i].active && s_tc.peers[i].direct_ok) {
            return true;
        }
    }
    return false;
}

const char *tailcat_esp_get_invite(void)
{
    return s_tc.invite;
}

const char *tailcat_esp_get_ipv6_str(void)
{
    return s_tc.self_ip6_str;
}

esp_err_t tailcat_esp_rotate_psk(void)
{
    esp_fill_random(s_tc.psk, 32);
    if (s_tc.persist_keys_nvs) {
        nvs_handle_t h;
        if (nvs_open(TC_NVS_NS, NVS_READWRITE, &h) == ESP_OK) {
            nvs_set_blob(h, TC_NVS_KEY_PSK, s_tc.psk, 32);
            nvs_commit(h);
            nvs_close(h);
        }
    }
    regenerate_derived_and_invite();
    return ESP_OK;
}

int tailcat_esp_peer_count(void)
{
    int count = 0;
    for (int i = 0; i < TC_MAX_PEERS; ++i) {
        if (s_tc.peers[i].active) count++;
    }
    return count;
}

void tailcat_esp_format_diag(char *buf, size_t buf_size)
{
    if (!buf || buf_size == 0) return;
    struct wireguardif_diag d;
    wireguardif_get_diag(&d);
    unsigned ip6st = 0;
    unsigned nflags = 0;
    unsigned mtu6 = 0;
    if (s_tc.wg_netif) {
        nflags = s_tc.wg_netif->flags;
#if LWIP_IPV6
        ip6st = s_tc.wg_netif->ip6_addr_state[1];
#if LWIP_ND6_ALLOW_RA_UPDATES
        mtu6 = s_tc.wg_netif->mtu6;
#else
        mtu6 = s_tc.wg_netif->mtu;
#endif
#endif
    }
    int d_stage = 0, d_err = 0;
    uint32_t dns_ms = 0;
    tc_derp_get_diag(s_tc.derp, &d_stage, &d_err, &dns_ms);
    const char *pm = __atomic_load_n(&s_tc.portmap_status, __ATOMIC_ACQUIRE);
    snprintf(buf, buf_size,
             "path[urx=%lu utx=%lu rrx=%lu rtx=%lu stx=%lu srx=%lu ctx=%lu crx=%lu ptx=%lu prx=%lu pok=%lu mapped=%lu port=%u pmip=%lu pmport=%u] pm[%s] "
             "tc[ds=%d(%d) dnsMs=%lu clk=%u derpRx=%lu meow=%lu rxD=%lu decOk=%lu ka=%lu dropSrc=%lu(v%u) inOk=%lu inErr=%lu tx6=%lu txNR=%lu txErr=%lu(%ld) hk=%lu fl=0x%x st6=0x%x mtu6=%u] disco[hdr=%lu keymiss=%lu macfail=%lu]",
             (unsigned long)d.rx_in_direct, (unsigned long)__atomic_load_n(&s_tc.udp_data_tx, __ATOMIC_RELAXED),
             (unsigned long)d.rx_in_relay, (unsigned long)__atomic_load_n(&s_tc.derp_data_tx, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.stun_tx, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.stun_rx, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.cmm_tx, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.cmm_rx, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.ping_tx, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.ping_rx, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.pong_rx, __ATOMIC_RELAXED),
             (unsigned long)s_tc.stun_pub_ip_hbo, (unsigned)s_tc.stun_pub_port,
             (unsigned long)s_tc.portmap.gw_ext_ip_hbo, (unsigned)s_tc.portmap.public_port,
             pm ? pm : "idle",
             d_stage, d_err, (unsigned long)dns_ms, (unsigned)(time(NULL) >= 1704067200LL),
             (unsigned long)s_tc.derp_rx_cnt,
             (unsigned long)s_tc.meow_rx_cnt,
             (unsigned long)d.rx_data,
             (unsigned long)d.rx_decrypt_ok,
             (unsigned long)d.rx_keepalive,
             (unsigned long)d.rx_drop_src,
             (unsigned)d.last_drop_ver,
             (unsigned long)d.rx_in_ok,
             (unsigned long)d.rx_in_err,
             (unsigned long)d.tx_v6,
             (unsigned long)d.tx_v6_noroute,
             (unsigned long)d.tx_v6_err,
             (long)d.last_tx_err,
             (unsigned long)s_tc.ip6_hook_hits,
             nflags, ip6st, mtu6,
             (unsigned long)__atomic_load_n(&s_tc.disco_udp_header, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.disco_udp_unknown, __ATOMIC_RELAXED),
             (unsigned long)__atomic_load_n(&s_tc.disco_udp_auth_fail, __ATOMIC_RELAXED));
}
