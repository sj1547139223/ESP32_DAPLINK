#include "tc_upnp.h"

#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/select.h>
#include <unistd.h>
#include "esp_random.h"
#include "lwip/inet.h"
#include "lwip/sockets.h"

enum {
    ST_IDLE = 0,
    ST_SSDP,
    ST_FETCH_DESC,
    ST_GET_EXT_IP,
    ST_ADD_MAP,
};

enum {
    CAP_NONE = 0,
    CAP_URLBASE,
    CAP_SVCTYPE,
    CAP_CTLURL,
    CAP_EXTIP,
    CAP_ERRCODE,
};

enum {
    UPNP_SSDP_PORT = 1900,
    UPNP_SSDP_TRIES = 3,
    UPNP_SSDP_STEP_MS = 1200,
    UPNP_HTTP_TIMEOUT_MS = 4500,
    UPNP_LEASE_SECONDS = 600,
};

static const char *const kSsdpTargets[] = {
    "urn:schemas-upnp-org:service:WANIPConnection:1",
    "urn:schemas-upnp-org:service:WANPPPConnection:1",
    "urn:schemas-upnp-org:device:InternetGatewayDevice:1",
    "urn:schemas-upnp-org:device:InternetGatewayDevice:2",
};

static const char *const kWantServices[] = {
    "urn:schemas-upnp-org:service:WANIPConnection:1",
    "urn:schemas-upnp-org:service:WANIPConnection:2",
    "urn:schemas-upnp-org:service:WANPPPConnection:1",
};

static bool upnp_unicast_v4(uint32_t ip)
{
    return ip >= 0x01000000u && (ip >> 24) != 127u && ip < 0xe0000000u;
}

static bool upnp_public_v4(uint32_t ip)
{
    return upnp_unicast_v4(ip) && (ip >> 24) != 10u && (ip & 0xffc00000u) != 0x64400000u &&
           (ip >> 16) != 0xa9feu && (ip & 0xfff00000u) != 0xac100000u &&
           (ip >> 16) != 0xc0a8u && (ip >> 8) != 0xc00000u && (ip >> 8) != 0xc00002u &&
           (ip >> 8) != 0xc05863u && (ip & 0xfffe0000u) != 0xc6120000u &&
           (ip >> 8) != 0xc63364u && (ip >> 8) != 0xcb0071u;
}

static void close_fd(tc_upnp_t *u)
{
    if (u->fd >= 0) {
        close(u->fd);
        u->fd = -1;
    }
    u->tcp_connected = false;
}

static void format_ipv4_nbo(uint32_t ip_nbo, char out[16])
{
    uint32_t h = ntohl(ip_nbo);
    snprintf(out, 16, "%u.%u.%u.%u",
             (unsigned)((h >> 24) & 0xffu), (unsigned)((h >> 16) & 0xffu),
             (unsigned)((h >> 8) & 0xffu), (unsigned)(h & 0xffu));
}

static bool parse_ipv4_strict(const char *s, uint32_t *out_hbo)
{
    while (*s == ' ' || *s == '\t' || *s == '\r' || *s == '\n') ++s;
    uint32_t parts[4] = {0};
    for (int i = 0; i < 4; ++i) {
        if (!isdigit((unsigned char)*s)) return false;
        uint32_t val = 0;
        int digits = 0;
        if (*s == '0' && isdigit((unsigned char)s[1])) return false;
        while (isdigit((unsigned char)*s)) {
            val = val * 10u + (uint32_t)(*s - '0');
            if (val > 255u || ++digits > 3) return false;
            ++s;
        }
        parts[i] = val;
        if (i < 3) {
            if (*s != '.') return false;
            ++s;
        }
    }
    while (*s == ' ' || *s == '\t' || *s == '\r' || *s == '\n') ++s;
    if (*s != '\0') return false;
    *out_hbo = (parts[0] << 24) | (parts[1] << 16) | (parts[2] << 8) | parts[3];
    return true;
}

static bool ascii_ieq(const char *a, const char *b)
{
    while (*a && *b) {
        if (tolower((unsigned char)*a) != tolower((unsigned char)*b)) return false;
        ++a;
        ++b;
    }
    return *a == '\0' && *b == '\0';
}

static bool ascii_iprefix(const char *s, const char *prefix)
{
    while (*prefix) {
        if (tolower((unsigned char)*s) != tolower((unsigned char)*prefix)) return false;
        ++s;
        ++prefix;
    }
    return true;
}

/* Strictly validate http://<gateway_ipv4>[:port][/path] against expected gateway_nbo. */
static bool parse_gateway_http_url(const char *url, uint32_t gateway_nbo,
                                   uint16_t *out_port, char out_path[TC_UPNP_MAX_PATH])
{
    while (*url == ' ' || *url == '\t') ++url;
    if (!ascii_iprefix(url, "http://")) return false;
    const char *p = url + 7;

    char host[20];
    size_t hlen = 0;
    while (*p && *p != ':' && *p != '/' && *p != '?' && *p != '#') {
        if (hlen + 1 >= sizeof(host)) return false;
        host[hlen++] = *p++;
    }
    host[hlen] = '\0';

    uint32_t host_hbo = 0;
    if (!parse_ipv4_strict(host, &host_hbo) || htonl(host_hbo) != gateway_nbo) return false;

    uint16_t port = 80;
    if (*p == ':') {
        ++p;
        if (!isdigit((unsigned char)*p)) return false;
        uint32_t v = 0;
        while (isdigit((unsigned char)*p)) {
            v = v * 10u + (uint32_t)(*p - '0');
            if (v > 65535u) return false;
            ++p;
        }
        if (v == 0) return false;
        port = (uint16_t)v;
    }

    if (*p == '\0') {
        out_path[0] = '/';
        out_path[1] = '\0';
    } else if (*p == '/') {
        size_t plen = 0;
        while (*p && *p != '\r' && *p != '\n' && *p != ' ' && *p != '\t' && *p != '#') {
            if ((unsigned char)*p < 0x21u || (unsigned char)*p > 0x7eu) return false;
            if (plen + 1 >= TC_UPNP_MAX_PATH) return false;
            out_path[plen++] = *p++;
        }
        while (*p == ' ' || *p == '\t' || *p == '\r' || *p == '\n') ++p;
        if (*p != '\0') return false;
        out_path[plen] = '\0';
    } else {
        return false;
    }

    *out_port = port;
    return true;
}

static bool resolve_control_url(const tc_upnp_t *u, const char *raw,
                                uint16_t *out_port, char out_path[TC_UPNP_MAX_PATH])
{
    while (*raw == ' ' || *raw == '\t' || *raw == '\r' || *raw == '\n') ++raw;
    if (*raw == '\0') return false;

    if (ascii_iprefix(raw, "http://")) {
        return parse_gateway_http_url(raw, u->gateway_nbo, out_port, out_path);
    }
    if (ascii_iprefix(raw, "https://") || strstr(raw, "://") != NULL) {
        return false;
    }

    uint16_t base_port = u->url_base_port ? u->url_base_port : u->desc_port;
    const char *base_path = u->url_base_port ? u->url_base_path : u->desc_path;

    char clean[TC_UPNP_MAX_PATH];
    size_t clen = 0;
    while (raw[clen] && raw[clen] != '\r' && raw[clen] != '\n' &&
           raw[clen] != ' ' && raw[clen] != '\t' && raw[clen] != '#') {
        if ((unsigned char)raw[clen] < 0x21u || (unsigned char)raw[clen] > 0x7eu) return false;
        if (clen + 1 >= sizeof(clean)) return false;
        clean[clen] = raw[clen];
        ++clen;
    }
    clean[clen] = '\0';
    if (clen == 0) return false;

    if (clean[0] == '/') {
        memcpy(out_path, clean, clen + 1);
        *out_port = base_port;
        return true;
    }

    const char *slash = strrchr(base_path, '/');
    size_t dir_len = slash ? (size_t)(slash - base_path + 1) : 1u;
    if (dir_len + clen >= TC_UPNP_MAX_PATH) return false;
    if (slash) {
        memcpy(out_path, base_path, dir_len);
    } else {
        out_path[0] = '/';
        dir_len = 1;
    }
    memcpy(out_path + dir_len, clean, clen + 1);
    *out_port = base_port;
    return true;
}

static bool extract_ssdp_location(const char *pkt, size_t len, uint32_t gateway_nbo,
                                  uint16_t *out_port, char out_path[TC_UPNP_MAX_PATH])
{
    size_t pos = 0;
    while (pos < len) {
        size_t end = pos;
        while (end < len && pkt[end] != '\n') ++end;
        size_t l = end - pos;
        if (l > 0 && pkt[pos + l - 1] == '\r') --l;
        if (l > 9 && ascii_iprefix(pkt + pos, "location:")) {
            char val[TC_UPNP_MAX_PATH + 32];
            size_t vlen = l - 9;
            if (vlen >= sizeof(val)) vlen = sizeof(val) - 1;
            memcpy(val, pkt + pos + 9, vlen);
            val[vlen] = '\0';
            if (parse_gateway_http_url(val, gateway_nbo, out_port, out_path)) {
                return true;
            }
        }
        pos = end + 1;
    }
    return false;
}

static bool is_wanted_service(const char *svctype)
{
    for (size_t i = 0; i < sizeof(kWantServices) / sizeof(kWantServices[0]); ++i) {
        if (strcmp(svctype, kWantServices[i]) == 0) return true;
    }
    return false;
}

static void record_service(tc_upnp_t *u)
{
    if (!is_wanted_service(u->cur_svc_type) || u->cur_ctl_url[0] == '\0') return;
    uint16_t port = 0;
    char path[TC_UPNP_MAX_PATH];
    if (!resolve_control_url(u, u->cur_ctl_url, &port, path)) return;

    for (uint8_t i = 0; i < u->service_count; ++i) {
        if (strcmp(u->services[i].service_type, u->cur_svc_type) == 0 &&
            u->services[i].control_port == port &&
            strcmp(u->services[i].control_path, path) == 0) {
            return;
        }
    }
    if (u->service_count >= TC_UPNP_MAX_SVCS) return;
    tc_upnp_service_t *dst = &u->services[u->service_count++];
    strncpy(dst->service_type, u->cur_svc_type, sizeof(dst->service_type) - 1);
    dst->service_type[sizeof(dst->service_type) - 1] = '\0';
    strncpy(dst->control_path, path, sizeof(dst->control_path) - 1);
    dst->control_path[sizeof(dst->control_path) - 1] = '\0';
    dst->control_port = port;
}

static const char *local_tag_name(const char *tag)
{
    const char *colon = strchr(tag, ':');
    return colon ? colon + 1 : tag;
}

static void trim_val(char *s)
{
    size_t len = strlen(s);
    while (len > 0 && (s[len - 1] == ' ' || s[len - 1] == '\t' ||
                       s[len - 1] == '\r' || s[len - 1] == '\n')) {
        s[--len] = '\0';
    }
    size_t lead = 0;
    while (s[lead] == ' ' || s[lead] == '\t' || s[lead] == '\r' || s[lead] == '\n') ++lead;
    if (lead) memmove(s, s + lead, len - lead + 1);
}

static void xml_handle_tag(tc_upnp_t *u)
{
    u->tag_buf[u->tag_len] = '\0';
    char *t = u->tag_buf;
    while (*t == ' ' || *t == '\t' || *t == '\r' || *t == '\n') ++t;
    if (*t == '?' || *t == '!' || *t == '\0') return;

    bool closing = false;
    if (*t == '/') {
        closing = true;
        ++t;
    }
    char *end = t;
    while (*end && *end != ' ' && *end != '\t' && *end != '\r' && *end != '\n' && *end != '/') ++end;
    bool self_close = false;
    if (u->tag_len > 0 && u->tag_buf[u->tag_len - 1] == '/') self_close = true;
    *end = '\0';

    const char *name = local_tag_name(t);
    if (u->stage == ST_FETCH_DESC) {
        if (!closing && !self_close) {
            if (ascii_ieq(name, "service")) {
                u->in_service = true;
                u->cur_svc_type[0] = '\0';
                u->cur_ctl_url[0] = '\0';
            } else if (ascii_ieq(name, "URLBase")) {
                u->capture_kind = CAP_URLBASE;
                u->val_len = 0;
            } else if (u->in_service && ascii_ieq(name, "serviceType")) {
                u->capture_kind = CAP_SVCTYPE;
                u->val_len = 0;
            } else if (u->in_service && ascii_ieq(name, "controlURL")) {
                u->capture_kind = CAP_CTLURL;
                u->val_len = 0;
            }
        } else if (closing) {
            u->val_buf[u->val_len] = '\0';
            trim_val(u->val_buf);
            if (u->capture_kind == CAP_URLBASE && ascii_ieq(name, "URLBase")) {
                uint16_t bp = 0;
                char bpath[TC_UPNP_MAX_PATH];
                if (parse_gateway_http_url(u->val_buf, u->gateway_nbo, &bp, bpath)) {
                    u->url_base_port = bp;
                    memcpy(u->url_base_path, bpath, sizeof(u->url_base_path));
                }
            } else if (u->capture_kind == CAP_SVCTYPE && ascii_ieq(name, "serviceType")) {
                strncpy(u->cur_svc_type, u->val_buf, sizeof(u->cur_svc_type) - 1);
                u->cur_svc_type[sizeof(u->cur_svc_type) - 1] = '\0';
            } else if (u->capture_kind == CAP_CTLURL && ascii_ieq(name, "controlURL")) {
                strncpy(u->cur_ctl_url, u->val_buf, sizeof(u->cur_ctl_url) - 1);
                u->cur_ctl_url[sizeof(u->cur_ctl_url) - 1] = '\0';
            } else if (ascii_ieq(name, "service") && u->in_service) {
                record_service(u);
                u->in_service = false;
            }
            u->capture_kind = CAP_NONE;
            u->val_len = 0;
        }
    } else {
        if (!closing && !self_close) {
            if (ascii_ieq(name, "NewExternalIPAddress")) {
                u->capture_kind = CAP_EXTIP;
                u->val_len = 0;
            } else if (ascii_ieq(name, "errorCode")) {
                u->capture_kind = CAP_ERRCODE;
                u->val_len = 0;
            }
        } else if (closing) {
            u->val_buf[u->val_len] = '\0';
            trim_val(u->val_buf);
            if (u->capture_kind == CAP_EXTIP && ascii_ieq(name, "NewExternalIPAddress")) {
                strncpy(u->ext_ip_str, u->val_buf, sizeof(u->ext_ip_str) - 1);
                u->ext_ip_str[sizeof(u->ext_ip_str) - 1] = '\0';
            } else if (u->capture_kind == CAP_ERRCODE && ascii_ieq(name, "errorCode")) {
                u->soap_error = atoi(u->val_buf);
            }
            u->capture_kind = CAP_NONE;
            u->val_len = 0;
        }
    }
}

static void xml_feed(tc_upnp_t *u, const uint8_t *buf, size_t len)
{
    for (size_t i = 0; i < len; ++i) {
        char c = (char)buf[i];
        if (u->xml_mode == 0) {
            if (c == '<') {
                u->xml_mode = 1;
                u->tag_len = 0;
            } else if (u->capture_kind != CAP_NONE) {
                if (u->val_len + 1 < sizeof(u->val_buf)) {
                    u->val_buf[u->val_len++] = c;
                }
            }
        } else {
            if (c == '>') {
                xml_handle_tag(u);
                u->xml_mode = 0;
                u->tag_len = 0;
            } else if (u->tag_len + 1 < sizeof(u->tag_buf)) {
                u->tag_buf[u->tag_len++] = c;
            }
        }
    }
}

static void http_feed_body(tc_upnp_t *u, const uint8_t *data, size_t len)
{
    if (!u->http_chunked) {
        if (u->http_has_clen) {
            size_t rem = u->http_body_rx < u->http_clen ? u->http_clen - u->http_body_rx : 0;
            if (len > rem) len = rem;
        }
        u->http_body_rx += len;
        xml_feed(u, data, len);
        return;
    }
    size_t i = 0;
    while (i < len && u->chunk_state != 3) {
        if (u->chunk_state == 0) {
            char c = (char)data[i++];
            if (c == '\n') {
                u->line_buf[u->line_len] = '\0';
                char *semi = strchr(u->line_buf, ';');
                if (semi) *semi = '\0';
                unsigned long sz = strtoul(u->line_buf, NULL, 16);
                u->line_len = 0;
                if (sz == 0) {
                    u->chunk_state = 3;
                } else {
                    u->chunk_rem = (size_t)sz;
                    u->chunk_state = 1;
                }
            } else if (c != '\r' && u->line_len + 1 < sizeof(u->line_buf)) {
                u->line_buf[u->line_len++] = c;
            }
        } else if (u->chunk_state == 1) {
            size_t avail = len - i;
            size_t take = avail < u->chunk_rem ? avail : u->chunk_rem;
            xml_feed(u, data + i, take);
            i += take;
            u->chunk_rem -= take;
            if (u->chunk_rem == 0) u->chunk_state = 2;
        } else {
            char c = (char)data[i++];
            if (c == '\n') u->chunk_state = 0;
        }
    }
}

static void http_feed(tc_upnp_t *u, const uint8_t *data, size_t len)
{
    size_t i = 0;
    while (i < len && !u->http_headers_done) {
        char c = (char)data[i++];
        if (c == '\n') {
            u->line_buf[u->line_len] = '\0';
            if (u->line_len > 0 && u->line_buf[u->line_len - 1] == '\r') {
                u->line_buf[--u->line_len] = '\0';
            }
            if (u->http_status == 0 && ascii_iprefix(u->line_buf, "http/")) {
                const char *sp = strchr(u->line_buf, ' ');
                if (sp) u->http_status = (uint16_t)atoi(sp + 1);
            } else if (u->line_len == 0) {
                u->http_headers_done = true;
            } else if (ascii_iprefix(u->line_buf, "content-length:")) {
                const char *p = u->line_buf + 15;
                while (*p == ' ' || *p == '\t') ++p;
                if (isdigit((unsigned char)*p)) {
                    u->http_clen = (size_t)strtoul(p, NULL, 10);
                    u->http_has_clen = true;
                }
            } else if (ascii_iprefix(u->line_buf, "transfer-encoding:")) {
                const char *p = u->line_buf + 18;
                while (*p) {
                    if (ascii_iprefix(p, "chunked")) {
                        u->http_chunked = true;
                        break;
                    }
                    ++p;
                }
            }
            u->line_len = 0;
        } else if (u->line_len + 1 < sizeof(u->line_buf)) {
            u->line_buf[u->line_len++] = c;
        }
    }
    if (i < len && u->http_headers_done) {
        http_feed_body(u, data + i, len - i);
    }
}

static bool start_http_tx(tc_upnp_t *u, uint64_t now_ms, uint16_t port)
{
    close_fd(u);
    u->http_headers_done = false;
    u->http_chunked = false;
    u->http_has_clen = false;
    u->http_status = 0;
    u->http_clen = 0;
    u->http_body_rx = 0;
    u->tx_sent = 0;
    u->line_len = 0;
    u->chunk_state = 0;
    u->chunk_rem = 0;
    u->xml_mode = 0;
    u->in_service = false;
    u->capture_kind = CAP_NONE;
    u->tag_len = 0;
    u->val_len = 0;
    u->ext_ip_str[0] = '\0';
    u->soap_error = 0;

    int fd = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (fd < 0) return false;
    int flags = fcntl(fd, F_GETFL, 0);
    if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) < 0) {
        close(fd);
        return false;
    }
    struct sockaddr_in local = { .sin_family = AF_INET };
    local.sin_addr.s_addr = u->station_nbo;
    if (bind(fd, (struct sockaddr *)&local, sizeof(local)) < 0) {
        close(fd);
        return false;
    }
    struct sockaddr_in dst = { .sin_family = AF_INET, .sin_port = htons(port) };
    dst.sin_addr.s_addr = u->gateway_nbo;
    int rc = connect(fd, (struct sockaddr *)&dst, sizeof(dst));
    if (rc < 0 && errno != EINPROGRESS && errno != EWOULDBLOCK) {
        close(fd);
        return false;
    }
    u->fd = fd;
    u->tcp_connected = (rc == 0);
    u->deadline_ms = now_ms + UPNP_HTTP_TIMEOUT_MS;
    return true;
}

static bool begin_fetch_desc(tc_upnp_t *u, uint64_t now_ms)
{
    char gw_ip[16];
    format_ipv4_nbo(u->gateway_nbo, gw_ip);
    int n = snprintf(u->tx_buf, sizeof(u->tx_buf),
                     "GET %s HTTP/1.1\r\n"
                     "Host: %s:%u\r\n"
                     "User-Agent: ESP32-DAPLink/1.0\r\n"
                     "Connection: close\r\n\r\n",
                     u->desc_path, gw_ip, (unsigned)u->desc_port);
    if (n <= 0 || (size_t)n >= sizeof(u->tx_buf)) return false;
    u->tx_len = (size_t)n;
    u->url_base_port = 0;
    u->url_base_path[0] = '\0';
    u->service_count = 0;
    u->service_idx = 0;
    u->stage = ST_FETCH_DESC;
    return start_http_tx(u, now_ms, u->desc_port);
}

static bool build_soap_post(tc_upnp_t *u, const tc_upnp_service_t *svc,
                            const char *action, const char *body)
{
    char gw_ip[16];
    format_ipv4_nbo(u->gateway_nbo, gw_ip);
    size_t blen = strlen(body);
    int n = snprintf(u->tx_buf, sizeof(u->tx_buf),
                     "POST %s HTTP/1.1\r\n"
                     "Host: %s:%u\r\n"
                     "Content-Type: text/xml; charset=\"utf-8\"\r\n"
                     "SOAPAction: \"%s#%s\"\r\n"
                     "Content-Length: %u\r\n"
                     "Connection: close\r\n\r\n%s",
                     svc->control_path, gw_ip, (unsigned)svc->control_port,
                     svc->service_type, action, (unsigned)blen, body);
    if (n <= 0 || (size_t)n >= sizeof(u->tx_buf)) return false;
    u->tx_len = (size_t)n;
    return true;
}

static bool begin_get_ext_ip(tc_upnp_t *u, uint64_t now_ms)
{
    if (u->service_idx >= u->service_count) return false;
    const tc_upnp_service_t *svc = &u->services[u->service_idx];
    char body[320];
    int n = snprintf(body, sizeof(body),
                     "<?xml version=\"1.0\"?>"
                     "<s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\" "
                     "s:encodingStyle=\"http://schemas.xmlsoap.org/soap/encoding/\">"
                     "<s:Body><u:GetExternalIPAddress xmlns:u=\"%s\"/></s:Body></s:Envelope>",
                     svc->service_type);
    if (n <= 0 || (size_t)n >= sizeof(body)) return false;
    if (!build_soap_post(u, svc, "GetExternalIPAddress", body)) return false;
    u->stage = ST_GET_EXT_IP;
    return start_http_tx(u, now_ms, svc->control_port);
}

static bool begin_add_mapping(tc_upnp_t *u, uint64_t now_ms)
{
    if (u->service_idx >= u->service_count) return false;
    const tc_upnp_service_t *svc = &u->services[u->service_idx];
    char sta_ip[16];
    format_ipv4_nbo(u->station_nbo, sta_ip);
    char body[768];
    int n = snprintf(body, sizeof(body),
                     "<?xml version=\"1.0\"?>"
                     "<s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\" "
                     "s:encodingStyle=\"http://schemas.xmlsoap.org/soap/encoding/\">"
                     "<s:Body><u:AddPortMapping xmlns:u=\"%s\">"
                     "<NewRemoteHost></NewRemoteHost>"
                     "<NewExternalPort>%u</NewExternalPort>"
                     "<NewProtocol>UDP</NewProtocol>"
                     "<NewInternalPort>%u</NewInternalPort>"
                     "<NewInternalClient>%s</NewInternalClient>"
                     "<NewEnabled>1</NewEnabled>"
                     "<NewPortMappingDescription>ESP32-DAPLink</NewPortMappingDescription>"
                     "<NewLeaseDuration>%u</NewLeaseDuration>"
                     "</u:AddPortMapping></s:Body></s:Envelope>",
                     svc->service_type, (unsigned)u->ext_port, (unsigned)u->local_port,
                     sta_ip, (unsigned)UPNP_LEASE_SECONDS);
    if (n <= 0 || (size_t)n >= sizeof(body)) return false;
    if (!build_soap_post(u, svc, "AddPortMapping", body)) return false;
    u->stage = ST_ADD_MAP;
    return start_http_tx(u, now_ms, svc->control_port);
}

static bool open_ssdp_socket(tc_upnp_t *u)
{
    close_fd(u);
    int fd = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    if (fd < 0) return false;
    int flags = fcntl(fd, F_GETFL, 0);
    struct sockaddr_in local = { .sin_family = AF_INET };
    local.sin_addr.s_addr = u->station_nbo;
    if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) < 0 ||
        bind(fd, (struct sockaddr *)&local, sizeof(local)) < 0) {
        close(fd);
        return false;
    }
    struct in_addr mif = { .s_addr = u->station_nbo };
    (void)setsockopt(fd, IPPROTO_IP, IP_MULTICAST_IF, &mif, sizeof(mif));
    uint8_t ttl = 1;
    (void)setsockopt(fd, IPPROTO_IP, IP_MULTICAST_TTL, &ttl, sizeof(ttl));
    u->fd = fd;
    return true;
}

static void send_ssdp_burst(tc_upnp_t *u, bool multicast)
{
    if (u->fd < 0 && !open_ssdp_socket(u)) return;
    struct sockaddr_in dst = { .sin_family = AF_INET, .sin_port = htons(UPNP_SSDP_PORT) };
    dst.sin_addr.s_addr = multicast ? htonl(0xeffffffau) : u->gateway_nbo; /* 239.255.255.250 */

    for (size_t i = 0; i < sizeof(kSsdpTargets) / sizeof(kSsdpTargets[0]); ++i) {
        char req[224];
        int n = snprintf(req, sizeof(req),
                         "M-SEARCH * HTTP/1.1\r\n"
                         "HOST: 239.255.255.250:1900\r\n"
                         "MAN: \"ssdp:discover\"\r\n"
                         "MX: 2\r\n"
                         "ST: %s\r\n\r\n",
                         kSsdpTargets[i]);
        if (n > 0 && (size_t)n < sizeof(req)) {
            (void)sendto(u->fd, req, (size_t)n, 0, (struct sockaddr *)&dst, sizeof(dst));
        }
    }
}

void tc_upnp_init(tc_upnp_t *u)
{
    memset(u, 0, sizeof(*u));
    u->fd = -1;
}

void tc_upnp_reset(tc_upnp_t *u)
{
    close_fd(u);
    tc_upnp_init(u);
}

void tc_upnp_start(tc_upnp_t *u, uint64_t now_ms, uint32_t station_nbo,
                   uint32_t gateway_nbo, uint16_t local_port,
                   uint16_t preferred_ext_port, bool want_lease)
{
    close_fd(u);
    memset(u, 0, sizeof(*u));
    u->fd = -1;
    u->stage = ST_SSDP;
    u->want_lease = want_lease;
    u->station_nbo = station_nbo;
    u->gateway_nbo = gateway_nbo;
    u->local_port = local_port;
    u->ext_port = preferred_ext_port ? preferred_ext_port : local_port;
    u->next_ssdp_ms = now_ms;
    u->deadline_ms = now_ms + UPNP_SSDP_TRIES * UPNP_SSDP_STEP_MS + 1500;
}

void tc_upnp_start_renew(tc_upnp_t *u, uint64_t now_ms, uint32_t station_nbo,
                         uint32_t gateway_nbo, uint16_t local_port,
                         uint16_t current_ext_port)
{
    if (u->station_nbo != station_nbo || u->gateway_nbo != gateway_nbo ||
        u->service_count == 0 || u->service_idx >= u->service_count) {
        tc_upnp_start(u, now_ms, station_nbo, gateway_nbo, local_port, current_ext_port, true);
        return;
    }
    u->want_lease = true;
    u->local_port = local_port;
    u->ext_port = current_ext_port ? current_ext_port : local_port;
    u->port_conflict_retried = false;
    if (!begin_get_ext_ip(u, now_ms)) {
        tc_upnp_start(u, now_ms, station_nbo, gateway_nbo, local_port, current_ext_port, true);
    }
}

/* Drive non-blocking TCP HTTP transaction. Returns: 0=pending, 1=done(EOF), -1=error/timeout. */
static int pump_http(tc_upnp_t *u, uint64_t now_ms)
{
    if (u->fd < 0) return -1;
    if (now_ms >= u->deadline_ms) {
        close_fd(u);
        return -1;
    }
    if (!u->tcp_connected) {
        fd_set wfds, efds;
        FD_ZERO(&wfds);
        FD_ZERO(&efds);
        FD_SET(u->fd, &wfds);
        FD_SET(u->fd, &efds);
        struct timeval tv = {0, 0};
        int r = select(u->fd + 1, NULL, &wfds, &efds, &tv);
        if (r < 0) {
            close_fd(u);
            return -1;
        }
        if (r == 0) return 0;
        int so_err = 0;
        socklen_t slen = sizeof(so_err);
        if (getsockopt(u->fd, SOL_SOCKET, SO_ERROR, &so_err, &slen) < 0 || so_err != 0) {
            close_fd(u);
            return -1;
        }
        u->tcp_connected = true;
    }

    while (u->tx_sent < u->tx_len) {
        ssize_t n = send(u->fd, u->tx_buf + u->tx_sent, u->tx_len - u->tx_sent, 0);
        if (n > 0) {
            u->tx_sent += (size_t)n;
        } else if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)) {
            return 0;
        } else {
            close_fd(u);
            return -1;
        }
    }

    uint8_t rx[512];
    for (int iter = 0; iter < 8; ++iter) {
        ssize_t n = recv(u->fd, rx, sizeof(rx), 0);
        if (n > 0) {
            http_feed(u, rx, (size_t)n);
            if ((u->http_chunked && u->chunk_state == 3) ||
                (u->http_headers_done && !u->http_chunked && u->http_has_clen &&
                 u->http_body_rx >= u->http_clen)) {
                close_fd(u);
                return 1;
            }
        } else if (n == 0) {
            close_fd(u);
            return 1;
        } else if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR) {
            return 0;
        } else {
            close_fd(u);
            return -1;
        }
    }
    return 0;
}

tc_upnp_result_t tc_upnp_tick(tc_upnp_t *u, uint64_t now_ms)
{
    if (u->stage == ST_IDLE) return TC_UPNP_RES_UNAVAILABLE;

    if (u->stage == ST_SSDP) {
        if (u->fd >= 0) {
            char rx[768];
            for (int i = 0; i < 6; ++i) {
                struct sockaddr_in src = {0};
                socklen_t slen = sizeof(src);
                ssize_t n = recvfrom(u->fd, rx, sizeof(rx) - 1, 0, (struct sockaddr *)&src, &slen);
                if (n <= 0) break;
                if (slen < sizeof(src) || src.sin_family != AF_INET ||
                    src.sin_addr.s_addr != u->gateway_nbo) {
                    continue;
                }
                rx[n] = '\0';
                if (extract_ssdp_location(rx, (size_t)n, u->gateway_nbo, &u->desc_port, u->desc_path)) {
                    if (begin_fetch_desc(u, now_ms)) {
                        return TC_UPNP_RES_PENDING;
                    }
                    u->stage = ST_IDLE;
                    return TC_UPNP_RES_ERROR;
                }
            }
        }
        if (u->ssdp_tries < UPNP_SSDP_TRIES && now_ms >= u->next_ssdp_ms) {
            /* Attempt 0 unicasts directly to the gateway; attempts 1..2 use standard TTL=1 SSDP. */
            send_ssdp_burst(u, u->ssdp_tries > 0);
            ++u->ssdp_tries;
            u->next_ssdp_ms = now_ms + UPNP_SSDP_STEP_MS;
        }
        if (now_ms >= u->deadline_ms) {
            close_fd(u);
            u->stage = ST_IDLE;
            return TC_UPNP_RES_UNAVAILABLE;
        }
        return TC_UPNP_RES_PENDING;
    }

    int http_rc = pump_http(u, now_ms);
    if (http_rc == 0) return TC_UPNP_RES_PENDING;

    if (u->stage == ST_FETCH_DESC) {
        if (http_rc < 0 || u->http_status != 200 || u->service_count == 0) {
            u->stage = ST_IDLE;
            return u->service_count == 0 ? TC_UPNP_RES_UNAVAILABLE : TC_UPNP_RES_ERROR;
        }
        u->service_idx = 0;
        if (!begin_get_ext_ip(u, now_ms)) {
            u->stage = ST_IDLE;
            return TC_UPNP_RES_ERROR;
        }
        return TC_UPNP_RES_PENDING;
    }

    if (u->stage == ST_GET_EXT_IP) {
        uint32_t ip_hbo = 0;
        bool parsed_ip = (http_rc > 0 && u->http_status == 200 &&
                          parse_ipv4_strict(u->ext_ip_str, &ip_hbo));
        bool valid_unicast = parsed_ip && upnp_unicast_v4(ip_hbo);
        bool is_pub = valid_unicast && upnp_public_v4(ip_hbo);
        if (!is_pub && u->service_idx + 1 < u->service_count) {
            /* Keep trying remaining services in case WANPPPConnection has the active public WAN. */
            if (valid_unicast && !u->ext_ip_hbo) u->ext_ip_hbo = ip_hbo;
            ++u->service_idx;
            if (begin_get_ext_ip(u, now_ms)) return TC_UPNP_RES_PENDING;
        }
        if (!valid_unicast && u->ext_ip_hbo && upnp_unicast_v4(u->ext_ip_hbo)) {
            ip_hbo = u->ext_ip_hbo;
            valid_unicast = true;
            is_pub = upnp_public_v4(ip_hbo);
        }
        if (!valid_unicast) {
            u->stage = ST_IDLE;
            if (parsed_ip) {
                u->ext_ip_hbo = ip_hbo;
                return TC_UPNP_RES_NON_PUBLIC;
            }
            return TC_UPNP_RES_ERROR;
        }
        u->ext_ip_hbo = ip_hbo;
        if (!u->want_lease) {
            u->stage = ST_IDLE;
            return is_pub ? TC_UPNP_RES_DISCOVERED : TC_UPNP_RES_NON_PUBLIC;
        }
        if (!begin_add_mapping(u, now_ms)) {
            u->stage = ST_IDLE;
            return TC_UPNP_RES_ERROR;
        }
        return TC_UPNP_RES_PENDING;
    }

    if (u->stage == ST_ADD_MAP) {
        if (http_rc > 0 && u->http_status == 200) {
            u->lease_s = UPNP_LEASE_SECONDS;
            u->stage = ST_IDLE;
            return TC_UPNP_RES_MAPPED;
        }
        if (u->soap_error == 718 && !u->port_conflict_retried) {
            /* External port already mapped to another LAN host: retry once with an ephemeral port. */
            u->port_conflict_retried = true;
            u->ext_port = (uint16_t)(40000u + (esp_random() % 20000u));
            if (begin_add_mapping(u, now_ms)) return TC_UPNP_RES_PENDING;
        }
        u->stage = ST_IDLE;
        if (u->soap_error == 725) return TC_UPNP_RES_PERM_ONLY;
        if (u->soap_error == 606 || u->soap_error == 716) return TC_UPNP_RES_DENIED;
        return TC_UPNP_RES_ERROR;
    }

    u->stage = ST_IDLE;
    return TC_UPNP_RES_ERROR;
}

void tc_upnp_release_sync(tc_upnp_t *u, uint16_t ext_port)
{
    if (!ext_port || u->service_count == 0 || u->service_idx >= u->service_count) return;
    const tc_upnp_service_t *svc = &u->services[u->service_idx];
    char body[420];
    int n = snprintf(body, sizeof(body),
                     "<?xml version=\"1.0\"?>"
                     "<s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\" "
                     "s:encodingStyle=\"http://schemas.xmlsoap.org/soap/encoding/\">"
                     "<s:Body><u:DeletePortMapping xmlns:u=\"%s\">"
                     "<NewRemoteHost></NewRemoteHost>"
                     "<NewExternalPort>%u</NewExternalPort>"
                     "<NewProtocol>UDP</NewProtocol>"
                     "</u:DeletePortMapping></s:Body></s:Envelope>",
                     svc->service_type, (unsigned)ext_port);
    if (n <= 0 || (size_t)n >= sizeof(body)) return;
    if (!build_soap_post(u, svc, "DeletePortMapping", body)) return;

    int fd = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (fd < 0) return;
    struct timeval tv = { .tv_sec = 0, .tv_usec = 300000 };
    (void)setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));
    (void)setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
    struct sockaddr_in local = { .sin_family = AF_INET };
    local.sin_addr.s_addr = u->station_nbo;
    struct sockaddr_in dst = { .sin_family = AF_INET, .sin_port = htons(svc->control_port) };
    dst.sin_addr.s_addr = u->gateway_nbo;
    if (bind(fd, (struct sockaddr *)&local, sizeof(local)) == 0 &&
        connect(fd, (struct sockaddr *)&dst, sizeof(dst)) == 0) {
        size_t sent = 0;
        while (sent < u->tx_len) {
            ssize_t w = send(fd, u->tx_buf + sent, u->tx_len - sent, 0);
            if (w <= 0) break;
            sent += (size_t)w;
        }
        char drain[128];
        (void)recv(fd, drain, sizeof(drain), 0);
    }
    close(fd);
}
