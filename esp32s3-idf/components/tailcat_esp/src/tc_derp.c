#include "tc_derp.h"

#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "esp_log.h"
#include "esp_random.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "freertos/task.h"
#include "lwip/api.h"
#include "lwip/dns.h"
#include "lwip/sockets.h"
#include "mbedtls/ctr_drbg.h"
#include "mbedtls/entropy.h"
#include "mbedtls/error.h"
#include "mbedtls/net_sockets.h"
#include "mbedtls/ssl.h"
#include "nacl_box.h"

#ifdef CONFIG_MBEDTLS_CERTIFICATE_BUNDLE
#include "esp_crt_bundle.h"
#endif

static const char *TAG = "tc_derp";

#define DERP_FRAME_SERVER_KEY      0x01
#define DERP_FRAME_CLIENT_INFO     0x02
#define DERP_FRAME_SERVER_INFO     0x03
#define DERP_FRAME_SEND_PACKET     0x04
#define DERP_FRAME_RECV_PACKET     0x05
#define DERP_FRAME_KEEP_ALIVE      0x06
#define DERP_FRAME_NOTE_PREFERRED  0x07
#define DERP_FRAME_PEER_GONE       0x08
#define DERP_FRAME_PING            0x12
#define DERP_FRAME_PONG            0x13

#define DERP_TX_QUEUE_DEPTH        24
#define DERP_MAX_FRAME_LEN         4096
#define DERP_HANDSHAKE_TIMEOUT_MS  12000

typedef struct {
    uint8_t dest_pubkey[32];
    uint8_t *data;
    size_t len;
} derp_tx_item_t;

struct tc_derp_client {
    char host[128];
    uint32_t ipv4_nbo;
    uint16_t port;
    bool verify_cert;
    uint8_t node_priv[32];
    uint8_t node_pub[32];
    tc_derp_recv_cb_t on_recv;
    tc_derp_state_cb_t on_state;
    void *cb_ctx;

    volatile bool stop_requested;
    volatile bool force_reconnect;
    volatile bool connected;
    volatile int stage;
    volatile int last_err;
    volatile uint32_t dns_ms;
    volatile uint32_t remote_ipv4_nbo;
    TaskHandle_t task;
    QueueHandle_t tx_queue;

    int sockfd;
    mbedtls_ssl_context ssl;
    mbedtls_ssl_config ssl_conf;
    mbedtls_entropy_context entropy;
    mbedtls_ctr_drbg_context ctr_drbg;
    uint8_t tx_wire_buf[37 + 1600];
};

static uint64_t now_ms(void)
{
    return (uint64_t)(esp_timer_get_time() / 1000LL);
}

static int bio_send(void *ctx, const unsigned char *buf, size_t len)
{
    int fd = *(int *)ctx;
    if (fd < 0) return MBEDTLS_ERR_NET_INVALID_CONTEXT;
    ssize_t ret = send(fd, buf, len, 0);
    if (ret < 0) {
        if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR) {
            return MBEDTLS_ERR_SSL_WANT_WRITE;
        }
        return MBEDTLS_ERR_NET_SEND_FAILED;
    }
    return (int)ret;
}

static int bio_recv(void *ctx, unsigned char *buf, size_t len)
{
    int fd = *(int *)ctx;
    if (fd < 0) return MBEDTLS_ERR_NET_INVALID_CONTEXT;
    ssize_t ret = recv(fd, buf, len, 0);
    if (ret < 0) {
        if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR) {
            return MBEDTLS_ERR_SSL_WANT_READ;
        }
        if (errno == ECONNRESET || errno == EPIPE) {
            return MBEDTLS_ERR_NET_CONN_RESET;
        }
        return MBEDTLS_ERR_NET_RECV_FAILED;
    }
    if (ret == 0) {
        return MBEDTLS_ERR_NET_CONN_RESET;
    }
    return (int)ret;
}

static void wait_sock_ready(int fd, bool for_write, int timeout_ms)
{
    if (fd < 0) return;
    fd_set fds;
    FD_ZERO(&fds);
    FD_SET(fd, &fds);
    struct timeval tv = { .tv_sec = timeout_ms / 1000, .tv_usec = (timeout_ms % 1000) * 1000 };
    select(fd + 1, for_write ? NULL : &fds, for_write ? &fds : NULL, NULL, &tv);
}

static int tls_write_all(tc_derp_client_t *c, const uint8_t *data, size_t len, int timeout_ms)
{
    size_t sent = 0;
    uint64_t start = now_ms();
    while (sent < len) {
        if (c->stop_requested) return -1;
        if (timeout_ms > 0 && (now_ms() - start) > (uint64_t)timeout_ms) {
            return -2;
        }
        int ret = mbedtls_ssl_write(&c->ssl, data + sent, len - sent);
        if (ret > 0) {
            sent += (size_t)ret;
        } else if (ret == MBEDTLS_ERR_SSL_WANT_WRITE) {
            wait_sock_ready(c->sockfd, true, 5);
        } else if (ret == MBEDTLS_ERR_SSL_WANT_READ) {
            wait_sock_ready(c->sockfd, false, 5);
        } else {
            return ret;
        }
    }
    return (int)sent;
}

static int tls_read_all(tc_derp_client_t *c, uint8_t *data, size_t len, int timeout_ms)
{
    size_t got = 0;
    uint64_t start = now_ms();
    while (got < len) {
        if (c->stop_requested) return -1;
        if (timeout_ms > 0 && (now_ms() - start) > (uint64_t)timeout_ms) {
            return -2;
        }
        int ret = mbedtls_ssl_read(&c->ssl, data + got, len - got);
        if (ret > 0) {
            got += (size_t)ret;
        } else if (ret == MBEDTLS_ERR_SSL_WANT_READ || ret == MBEDTLS_ERR_SSL_TIMEOUT) {
            wait_sock_ready(c->sockfd, false, 5);
        } else if (ret == MBEDTLS_ERR_SSL_WANT_WRITE) {
            wait_sock_ready(c->sockfd, true, 5);
        } else {
            return ret;
        }
    }
    return (int)got;
}

static int derp_write_frame(tc_derp_client_t *c, uint8_t frame_type,
                            const uint8_t *payload, uint32_t payload_len)
{
    if (5 + payload_len <= sizeof(c->tx_wire_buf)) {
        c->tx_wire_buf[0] = frame_type;
        c->tx_wire_buf[1] = (uint8_t)(payload_len >> 24);
        c->tx_wire_buf[2] = (uint8_t)(payload_len >> 16);
        c->tx_wire_buf[3] = (uint8_t)(payload_len >> 8);
        c->tx_wire_buf[4] = (uint8_t)(payload_len & 0xFF);
        if (payload_len > 0 && payload != NULL) {
            memcpy(c->tx_wire_buf + 5, payload, payload_len);
        }
        return tls_write_all(c, c->tx_wire_buf, 5 + payload_len, 5000) == (int)(5 + payload_len) ? 0 : -1;
    }
    uint8_t hdr[5] = {
        frame_type,
        (uint8_t)(payload_len >> 24),
        (uint8_t)(payload_len >> 16),
        (uint8_t)(payload_len >> 8),
        (uint8_t)(payload_len & 0xFF),
    };
    if (tls_write_all(c, hdr, sizeof(hdr), 5000) < 0) {
        return -1;
    }
    if (payload_len > 0 && payload != NULL) {
        if (tls_write_all(c, payload, payload_len, 5000) < 0) {
            return -1;
        }
    }
    return 0;
}

static int derp_send_packet_wire(tc_derp_client_t *c, const uint8_t dest[32],
                                 const uint8_t *data, size_t len)
{
    uint32_t total = (uint32_t)(32 + len);
    if (37 + len <= sizeof(c->tx_wire_buf)) {
        c->tx_wire_buf[0] = DERP_FRAME_SEND_PACKET;
        c->tx_wire_buf[1] = (uint8_t)(total >> 24);
        c->tx_wire_buf[2] = (uint8_t)(total >> 16);
        c->tx_wire_buf[3] = (uint8_t)(total >> 8);
        c->tx_wire_buf[4] = (uint8_t)(total & 0xFF);
        memcpy(c->tx_wire_buf + 5, dest, 32);
        if (len > 0 && data != NULL) {
            memcpy(c->tx_wire_buf + 37, data, len);
        }
        return tls_write_all(c, c->tx_wire_buf, 37 + len, 5000) < 0 ? -1 : 0;
    }
    uint8_t hdr[37];
    hdr[0] = DERP_FRAME_SEND_PACKET;
    hdr[1] = (uint8_t)(total >> 24);
    hdr[2] = (uint8_t)(total >> 16);
    hdr[3] = (uint8_t)(total >> 8);
    hdr[4] = (uint8_t)(total & 0xFF);
    memcpy(hdr + 5, dest, 32);
    if (tls_write_all(c, hdr, sizeof(hdr), 5000) < 0) {
        return -1;
    }
    if (len > 0 && data != NULL) {
        if (tls_write_all(c, data, len, 5000) < 0) {
            return -1;
        }
    }
    return 0;
}

static void derp_close_session(tc_derp_client_t *c)
{
    bool was_connected = c->connected;
    c->connected = false;
    if (was_connected && c->on_state) {
        c->on_state(false, c->cb_ctx);
    }
    if (c->sockfd >= 0) {
        int fl = fcntl(c->sockfd, F_GETFL, 0);
        if (fl >= 0) {
            fcntl(c->sockfd, F_SETFL, fl | O_NONBLOCK);
        }
        mbedtls_ssl_close_notify(&c->ssl);
        mbedtls_ssl_free(&c->ssl);
        mbedtls_ssl_config_free(&c->ssl_conf);
        mbedtls_ctr_drbg_free(&c->ctr_drbg);
        mbedtls_entropy_free(&c->entropy);
        close(c->sockfd);
        c->sockfd = -1;
    }
}

static esp_err_t derp_connect(tc_derp_client_t *c)
{
    derp_close_session(c);

    c->stage = 1; /* DNS */
    c->last_err = 0;
    c->dns_ms = 0;
    ip_addr_t addresses[DNS_MAX_HOST_IP] = {0};
    if (c->ipv4_nbo != 0) {
        ip_addr_set_ip4_u32_val(addresses[0], c->ipv4_nbo);
    } else {
        uint64_t start = now_ms();
        err_t dns_err = netconn_gethostbyname_addrtype(c->host, addresses, NETCONN_DNS_IPV4);
        c->dns_ms = (uint32_t)(now_ms() - start);
        if (dns_err != ERR_OK) {
            c->last_err = dns_err;
            ESP_LOGW(TAG, "DNS lookup for %s failed after %lu ms (lwIP %d)",
                     c->host, (unsigned long)c->dns_ms, (int)dns_err);
            return ESP_FAIL;
        }
    }

    c->stage = 2; /* TCP connect */
    int fd = -1;
    int last_err = EADDRNOTAVAIL;
    uint32_t connected_ipv4_nbo = 0;
    struct timeval tv = { .tv_sec = 8, .tv_usec = 0 };
    for (size_t i = 0; i < DNS_MAX_HOST_IP; ++i) {
        uint32_t ipv4_nbo = ip4_addr_get_u32(ip_2_ip4(&addresses[i]));
        if (!IP_IS_V4(&addresses[i]) || ipv4_nbo == 0) continue;
        struct sockaddr_in addr = {
            .sin_len = sizeof(addr),
            .sin_family = AF_INET,
            .sin_port = htons(c->port),
            .sin_addr.s_addr = ipv4_nbo,
        };
        int cand = socket(AF_INET, SOCK_STREAM, 0);
        if (cand < 0) {
            last_err = errno;
            continue;
        }
        int one = 1;
        int keep_idle = 20;
        int keep_intvl = 5;
        int keep_cnt = 3;
        setsockopt(cand, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one));
        setsockopt(cand, SOL_SOCKET, SO_KEEPALIVE, &one, sizeof(one));
        setsockopt(cand, IPPROTO_TCP, TCP_KEEPIDLE, &keep_idle, sizeof(keep_idle));
        setsockopt(cand, IPPROTO_TCP, TCP_KEEPINTVL, &keep_intvl, sizeof(keep_intvl));
        setsockopt(cand, IPPROTO_TCP, TCP_KEEPCNT, &keep_cnt, sizeof(keep_cnt));
        setsockopt(cand, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
        setsockopt(cand, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));
        if (connect(cand, (const struct sockaddr *)&addr, sizeof(addr)) == 0) {
            fd = cand;
            connected_ipv4_nbo = ipv4_nbo;
            break;
        }
        last_err = errno;
        close(cand);
    }
    if (fd < 0) {
        c->last_err = last_err;
        ESP_LOGW(TAG, "TCP connect failed to %s:%u (errno=%d)", c->host, (unsigned)c->port, last_err);
        return ESP_FAIL;
    }

    c->stage = 3; /* TLS handshake */

    mbedtls_ssl_init(&c->ssl);
    mbedtls_ssl_config_init(&c->ssl_conf);
    mbedtls_entropy_init(&c->entropy);
    mbedtls_ctr_drbg_init(&c->ctr_drbg);
    c->sockfd = fd;

    int ret = mbedtls_ctr_drbg_seed(&c->ctr_drbg, mbedtls_entropy_func, &c->entropy, NULL, 0);
    if (ret != 0) {
        ESP_LOGE(TAG, "ctr_drbg_seed failed: -0x%04x", -ret);
        derp_close_session(c);
        return ESP_FAIL;
    }

    ret = mbedtls_ssl_config_defaults(&c->ssl_conf,
                                      MBEDTLS_SSL_IS_CLIENT,
                                      MBEDTLS_SSL_TRANSPORT_STREAM,
                                      MBEDTLS_SSL_PRESET_DEFAULT);
    if (ret != 0) {
        derp_close_session(c);
        return ESP_FAIL;
    }

#ifdef CONFIG_MBEDTLS_CERTIFICATE_BUNDLE
    if (c->verify_cert) {
        mbedtls_ssl_conf_authmode(&c->ssl_conf, MBEDTLS_SSL_VERIFY_REQUIRED);
        if (esp_crt_bundle_attach(&c->ssl_conf) != ESP_OK) {
            ESP_LOGE(TAG, "esp_crt_bundle_attach failed");
            derp_close_session(c);
            return ESP_FAIL;
        }
    } else {
        mbedtls_ssl_conf_authmode(&c->ssl_conf, MBEDTLS_SSL_VERIFY_NONE);
    }
#else
    mbedtls_ssl_conf_authmode(&c->ssl_conf, MBEDTLS_SSL_VERIFY_NONE);
#endif
    mbedtls_ssl_conf_rng(&c->ssl_conf, mbedtls_ctr_drbg_random, &c->ctr_drbg);
    /* Pin to TLS 1.2 for compatibility with Let's Encrypt ECDSA certs on ESP-IDF mbedTLS. */
    mbedtls_ssl_conf_max_tls_version(&c->ssl_conf, MBEDTLS_SSL_VERSION_TLS1_2);

    ret = mbedtls_ssl_setup(&c->ssl, &c->ssl_conf);
    if (ret != 0) {
        ESP_LOGE(TAG, "mbedtls_ssl_setup failed: -0x%04x", -ret);
        derp_close_session(c);
        return ESP_FAIL;
    }
    ret = mbedtls_ssl_set_hostname(&c->ssl, c->host);
    if (ret != 0) {
        c->last_err = ret;
        derp_close_session(c);
        return ESP_FAIL;
    }
    mbedtls_ssl_set_bio(&c->ssl, &c->sockfd, bio_send, bio_recv, NULL);

    uint64_t deadline = now_ms() + DERP_HANDSHAKE_TIMEOUT_MS;
    while ((ret = mbedtls_ssl_handshake(&c->ssl)) != 0) {
        if ((ret == MBEDTLS_ERR_SSL_WANT_READ || ret == MBEDTLS_ERR_SSL_WANT_WRITE) &&
            now_ms() < deadline && !c->stop_requested) {
            vTaskDelay(pdMS_TO_TICKS(10));
            continue;
        }
        c->last_err = ret;
        ESP_LOGW(TAG, "TLS handshake failed with %s: -0x%04x", c->host, -ret);
        derp_close_session(c);
        return ESP_FAIL;
    }

    c->stage = 4; /* HTTP 101 Upgrade */

    char req[256];
    snprintf(req, sizeof(req),
             "GET /derp HTTP/1.1\r\n"
             "Host: %s\r\n"
             "Connection: Upgrade\r\n"
             "Upgrade: DERP\r\n\r\n",
             c->host);
    if (tls_write_all(c, (const uint8_t *)req, strlen(req), 5000) < 0) {
        derp_close_session(c);
        return ESP_FAIL;
    }

    /* Read HTTP response byte-by-byte until \r\n\r\n so we never over-read binary DERP frames. */
    uint8_t resp[512];
    size_t resp_len = 0;
    bool got_headers = false;
    while (resp_len + 1 < sizeof(resp)) {
        if (tls_read_all(c, resp + resp_len, 1, 8000) <= 0) {
            derp_close_session(c);
            return ESP_FAIL;
        }
        resp_len++;
        if (resp_len >= 4 &&
            resp[resp_len - 4] == '\r' && resp[resp_len - 3] == '\n' &&
            resp[resp_len - 2] == '\r' && resp[resp_len - 1] == '\n') {
            got_headers = true;
            break;
        }
    }
    resp[resp_len] = '\0';
    if (!got_headers || strncmp((char *)resp, "HTTP/1.1 101", 12) != 0) {
        ESP_LOGW(TAG, "DERP upgrade rejected: %.80s", (char *)resp);
        derp_close_session(c);
        return ESP_FAIL;
    }

    /* Frame 1: ServerKey (0x01) = 8-byte magic + 32-byte server pubkey. */
    uint8_t hdr[5];
    if (tls_read_all(c, hdr, 5, 8000) <= 0) {
        derp_close_session(c);
        return ESP_FAIL;
    }
    uint32_t flen = ((uint32_t)hdr[1] << 24) | ((uint32_t)hdr[2] << 16) |
                    ((uint32_t)hdr[3] << 8) | hdr[4];
    if (hdr[0] != DERP_FRAME_SERVER_KEY || flen < 40 || flen > 256) {
        ESP_LOGW(TAG, "Unexpected ServerKey frame type=0x%02x len=%lu", hdr[0], (unsigned long)flen);
        derp_close_session(c);
        return ESP_FAIL;
    }
    uint8_t sk_buf[256];
    if (tls_read_all(c, sk_buf, flen, 8000) <= 0) {
        derp_close_session(c);
        return ESP_FAIL;
    }
    static const uint8_t kDerpMagic[8] = { 0x44, 0x45, 0x52, 0x50, 0xf0, 0x9f, 0x94, 0x91 };
    if (memcmp(sk_buf, kDerpMagic, 8) != 0) {
        ESP_LOGW(TAG, "DERP ServerKey magic mismatch");
        derp_close_session(c);
        return ESP_FAIL;
    }
    const uint8_t *server_key = sk_buf + 8;

    /* Frame 2: ClientInfo (0x02) = node_pub(32) + nonce(24) + nacl_box(JSON). */
    static const char kClientInfoJson[] =
        "{\"Version\":2,\"CanAckPings\":true,\"IsProber\":false,\"AppName\":\"tailcat-server\"}";
    const size_t json_len = sizeof(kClientInfoJson) - 1;
    uint8_t nonce[NACL_BOX_NONCEBYTES];
    esp_fill_random(nonce, sizeof(nonce));

    uint8_t ci_payload[32 + NACL_BOX_NONCEBYTES + sizeof(kClientInfoJson) + NACL_BOX_MACBYTES];
    memcpy(ci_payload, c->node_pub, 32);
    memcpy(ci_payload + 32, nonce, NACL_BOX_NONCEBYTES);
    if (nacl_box(ci_payload + 32 + NACL_BOX_NONCEBYTES,
                 (const uint8_t *)kClientInfoJson, json_len,
                 nonce, server_key, c->node_priv) != 0) {
        derp_close_session(c);
        return ESP_FAIL;
    }
    const uint32_t ci_len = (uint32_t)(32 + NACL_BOX_NONCEBYTES + json_len + NACL_BOX_MACBYTES);
    if (derp_write_frame(c, DERP_FRAME_CLIENT_INFO, ci_payload, ci_len) < 0) {
        derp_close_session(c);
        return ESP_FAIL;
    }

    c->stage = 6; /* ServerInfo: nonce, authentication tag and at least a JSON object. */
    if (tls_read_all(c, hdr, sizeof(hdr), 8000) != (int)sizeof(hdr)) {
        derp_close_session(c);
        return ESP_FAIL;
    }
    uint32_t si_len = ((uint32_t)hdr[1] << 24) | ((uint32_t)hdr[2] << 16) |
                      ((uint32_t)hdr[3] << 8) | hdr[4];
    if (hdr[0] != DERP_FRAME_SERVER_INFO || si_len < NACL_BOX_NONCEBYTES + NACL_BOX_MACBYTES + 2 ||
        si_len > DERP_MAX_FRAME_LEN) {
        ESP_LOGW(TAG, "Unexpected ServerInfo frame type=0x%02x len=%lu", hdr[0], (unsigned long)si_len);
        derp_close_session(c);
        return ESP_FAIL;
    }
    uint8_t *info = malloc(si_len);
    if (!info) {
        derp_close_session(c);
        return ESP_ERR_NO_MEM;
    }
    int received = tls_read_all(c, info, si_len, 5000);
    free(info);
    if (received != (int)si_len) {
        derp_close_session(c);
        return ESP_FAIL;
    }

    /* Frame 4: NotePreferred (0x07). */
    uint8_t pref = 0x01;
    if (derp_write_frame(c, DERP_FRAME_NOTE_PREFERRED, &pref, 1) < 0 ||
        c->stop_requested || c->force_reconnect) {
        derp_close_session(c);
        return ESP_FAIL;
    }

    /* Switch to non-blocking I/O after handshake so RX polling never stalls TX replies. */
    int fl = fcntl(c->sockfd, F_GETFL, 0);
    if (fl >= 0) {
        fcntl(c->sockfd, F_SETFL, fl | O_NONBLOCK);
    }

    c->remote_ipv4_nbo = connected_ipv4_nbo;
    c->stage = 7; /* Connected */
    c->last_err = 0;
    c->connected = true;
    ESP_LOGI(TAG, "DERP connected: %s:%u", c->host, (unsigned)c->port);
    if (c->on_state) {
        c->on_state(true, c->cb_ctx);
    }
    return ESP_OK;
}

static int poll_derp_frame(tc_derp_client_t *c)
{
    uint8_t hdr[5];
    int n = mbedtls_ssl_read(&c->ssl, hdr, sizeof(hdr));
    if (n == MBEDTLS_ERR_SSL_WANT_READ || n == MBEDTLS_ERR_SSL_WANT_WRITE ||
        n == MBEDTLS_ERR_SSL_TIMEOUT) {
        return 0;
    }
    if (n <= 0) {
        return -1;
    }
    if (n < 5) {
        if (tls_read_all(c, hdr + n, (size_t)(5 - n), 5000) <= 0) {
            return -1;
        }
    }
    uint8_t ftype = hdr[0];
    uint32_t flen = ((uint32_t)hdr[1] << 24) | ((uint32_t)hdr[2] << 16) |
                    ((uint32_t)hdr[3] << 8) | hdr[4];
    if (flen == 0) {
        return 1;
    }
    if (flen > DERP_MAX_FRAME_LEN) {
        ESP_LOGW(TAG, "DERP frame too large: %lu", (unsigned long)flen);
        return -1;
    }
    uint8_t *buf = (uint8_t *)malloc(flen);
    if (!buf) {
        return -1;
    }
    if (tls_read_all(c, buf, flen, 5000) <= 0) {
        free(buf);
        return -1;
    }

    switch (ftype) {
    case DERP_FRAME_RECV_PACKET:
        if (flen > 32 && c->on_recv) {
            c->on_recv(buf, buf + 32, flen - 32, c->cb_ctx);
        }
        break;
    case DERP_FRAME_PING:
        derp_write_frame(c, DERP_FRAME_PONG, buf, flen);
        break;
    case DERP_FRAME_KEEP_ALIVE:
    case DERP_FRAME_PONG:
    case DERP_FRAME_PEER_GONE:
    default:
        break;
    }
    free(buf);
    return 1;
}

static void derp_io_task(void *arg)
{
    tc_derp_client_t *c = (tc_derp_client_t *)arg;
    uint32_t backoff_ms = 1000;
    uint64_t last_rx_ms = 0;
    uint64_t last_ping_tx_ms = 0;
    uint64_t last_active_ms = 0;

    while (!c->stop_requested) {
        if (c->force_reconnect) {
            c->force_reconnect = false;
            backoff_ms = 500;
            if (c->connected) {
                ESP_LOGI(TAG, "Network changed, forcing immediate DERP reconnect");
                derp_close_session(c);
            }
        }

        if (!c->connected) {
            if (derp_connect(c) == ESP_OK) {
                backoff_ms = 1000;
                last_rx_ms = now_ms();
                last_ping_tx_ms = last_rx_ms;
                last_active_ms = last_rx_ms;
            } else {
                uint32_t waited = 0;
                while (waited < backoff_ms && !c->stop_requested && !c->force_reconnect) {
                    vTaskDelay(pdMS_TO_TICKS(100));
                    waited += 100;
                }
                if (backoff_ms < 15000) {
                    backoff_ms *= 2;
                }
                continue;
            }
        }

        /* Drain pending outbound packets first. */
        derp_tx_item_t item;
        for (int i = 0; i < 16 && c->connected; ++i) {
            if (xQueueReceive(c->tx_queue, &item, 0) != pdTRUE) {
                break;
            }
            last_active_ms = now_ms();
            if (derp_send_packet_wire(c, item.dest_pubkey, item.data, item.len) < 0) {
                ESP_LOGW(TAG, "DERP TX failed, reconnecting");
                derp_close_session(c);
            }
            free(item.data);
        }
        if (!c->connected) {
            continue;
        }

        /* Drain immediately available incoming frames without blocking TX. */
        for (int burst = 0; burst < 12 && c->connected; ++burst) {
            int r = poll_derp_frame(c);
            if (r > 0) {
                last_rx_ms = now_ms();
                last_active_ms = last_rx_ms;
            } else if (r == 0) {
                break;
            } else {
                ESP_LOGW(TAG, "DERP RX error, reconnecting");
                derp_close_session(c);
                break;
            }
        }

        if (c->connected && uxQueueMessagesWaiting(c->tx_queue) == 0 &&
            mbedtls_ssl_get_bytes_avail(&c->ssl) == 0) {
            int wait_ms = (now_ms() - last_active_ms < 2000) ? 1 : 20;
            wait_sock_ready(c->sockfd, false, wait_ms);
        }

        /* True dead-session detection: send DERP PING after 20s of RX silence (at most
         * every 5s), and NEVER fake-update last_rx_ms on TX. If 35s pass with zero
         * incoming frames (PONG / KEEP_ALIVE / RECV_PACKET), reconnect immediately. */
        uint64_t now_t = now_ms();
        if (c->connected && (now_t - last_rx_ms) > 35000) {
            ESP_LOGW(TAG, "DERP session silent >35s, reconnecting");
            derp_close_session(c);
        } else if (c->connected && (now_t - last_rx_ms) > 20000 && (now_t - last_ping_tx_ms) >= 5000) {
            uint8_t ping_data[8];
            esp_fill_random(ping_data, sizeof(ping_data));
            last_ping_tx_ms = now_t;
            if (derp_write_frame(c, DERP_FRAME_PING, ping_data, sizeof(ping_data)) < 0) {
                derp_close_session(c);
            }
        }
    }

    derp_close_session(c);
    derp_tx_item_t item;
    while (xQueueReceive(c->tx_queue, &item, 0) == pdTRUE) {
        free(item.data);
    }
    vQueueDelete(c->tx_queue);
    c->tx_queue = NULL;
    c->task = NULL;
    free(c);
    vTaskDelete(NULL);
}

tc_derp_client_t *tc_derp_start(const tc_derp_config_t *cfg)
{
    if (!cfg || !cfg->host || !cfg->host[0]) {
        return NULL;
    }
    tc_derp_client_t *c = (tc_derp_client_t *)calloc(1, sizeof(tc_derp_client_t));
    if (!c) {
        return NULL;
    }
    strncpy(c->host, cfg->host, sizeof(c->host) - 1);
    c->ipv4_nbo = cfg->ipv4_nbo;
    c->port = cfg->port ? cfg->port : 443;
    c->verify_cert = cfg->verify_cert;
    memcpy(c->node_priv, cfg->node_priv, 32);
    memcpy(c->node_pub, cfg->node_pub, 32);
    c->on_recv = cfg->on_recv;
    c->on_state = cfg->on_state;
    c->cb_ctx = cfg->cb_ctx;
    c->sockfd = -1;

    c->tx_queue = xQueueCreate(DERP_TX_QUEUE_DEPTH, sizeof(derp_tx_item_t));
    if (!c->tx_queue) {
        free(c);
        return NULL;
    }
    if (xTaskCreatePinnedToCore(derp_io_task, "tc_derp", 10240, c, 5, &c->task, 0) != pdPASS) {
        vQueueDelete(c->tx_queue);
        free(c);
        return NULL;
    }
    return c;
}

void tc_derp_stop(tc_derp_client_t *client)
{
    if (!client) return;
    client->stop_requested = true;
}

void tc_derp_force_reconnect(tc_derp_client_t *client)
{
    if (client) {
        client->force_reconnect = true;
    }
}

bool tc_derp_is_connected(const tc_derp_client_t *client)
{
    return client && client->connected;
}

uint32_t tc_derp_remote_ipv4(const tc_derp_client_t *client)
{
    return client ? client->remote_ipv4_nbo : 0;
}

void tc_derp_get_diag(const tc_derp_client_t *client, int *stage, int *last_err,
                      uint32_t *dns_ms)
{
    if (stage) *stage = client ? client->stage : 0;
    if (last_err) *last_err = client ? client->last_err : 0;
    if (dns_ms) *dns_ms = client ? client->dns_ms : 0;
}

esp_err_t tc_derp_send_packet(tc_derp_client_t *client,
                              const uint8_t dest_pubkey[32],
                              const uint8_t *data,
                              size_t len)
{
    if (!client || !client->connected || !client->tx_queue || !data || len == 0) {
        return ESP_ERR_INVALID_STATE;
    }
    uint8_t *copy = (uint8_t *)malloc(len);
    if (!copy) {
        return ESP_ERR_NO_MEM;
    }
    memcpy(copy, data, len);

    derp_tx_item_t item;
    memcpy(item.dest_pubkey, dest_pubkey, 32);
    item.data = copy;
    item.len = len;

    if (xQueueSend(client->tx_queue, &item, 0) == pdTRUE) {
        return ESP_OK;
    }
    /* Drop oldest on backpressure. */
    derp_tx_item_t dropped;
    if (xQueueReceive(client->tx_queue, &dropped, 0) == pdTRUE) {
        free(dropped.data);
    }
    if (xQueueSend(client->tx_queue, &item, 0) == pdTRUE) {
        return ESP_OK;
    }
    free(copy);
    return ESP_ERR_TIMEOUT;
}
