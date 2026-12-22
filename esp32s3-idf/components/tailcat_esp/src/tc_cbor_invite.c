#include "tc_cbor_invite.h"

#include <stdio.h>
#include <string.h>

#include "mbedtls/md.h"
#include "x25519.h"

static const char kDiscoKeyLabel[] = "github.com/tailscale/tailcat disco key v1";
static const char kPairKeySalt[] = "esp32-daplink/tailcat/pair-key/v1";
#define TC_PAIR_KEY_PBKDF2_ITERS 16384U
#define TC_PAIR_KEY_MIN_LEN      6U

void tc_curve25519_clamp(uint8_t priv[32])
{
    priv[0] &= 248;
    priv[31] &= 127;
    priv[31] |= 64;
}

bool tc_derive_keys_from_pair_key(const char *pair_key,
                                  uint8_t node_priv_out[32],
                                  uint8_t psk_out[32])
{
    if (!pair_key || !node_priv_out || !psk_out) {
        return false;
    }
    while (*pair_key == ' ' || *pair_key == '\t' || *pair_key == '\r' || *pair_key == '\n') {
        ++pair_key;
    }
    size_t len = strlen(pair_key);
    while (len > 0 && (pair_key[len - 1] == ' ' || pair_key[len - 1] == '\t' ||
                       pair_key[len - 1] == '\r' || pair_key[len - 1] == '\n')) {
        --len;
    }
    if (len < TC_PAIR_KEY_MIN_LEN) {
        return false;
    }

    const mbedtls_md_info_t *md = mbedtls_md_info_from_type(MBEDTLS_MD_SHA256);
    if (!md) {
        return false;
    }
    mbedtls_md_context_t ctx;
    mbedtls_md_init(&ctx);
    if (mbedtls_md_setup(&ctx, md, 1) != 0 ||
        mbedtls_md_hmac_starts(&ctx, (const unsigned char *)pair_key, len) != 0) {
        mbedtls_md_free(&ctx);
        return false;
    }

    uint8_t dk[64];
    uint8_t u[32];
    const size_t salt_len = sizeof(kPairKeySalt) - 1;

    for (uint32_t block = 1; block <= 2; ++block) {
        uint8_t be_blk[4] = {
            (uint8_t)(block >> 24),
            (uint8_t)(block >> 16),
            (uint8_t)(block >> 8),
            (uint8_t)(block & 0xFF),
        };
        if (block > 1) {
            mbedtls_md_hmac_reset(&ctx);
        }
        mbedtls_md_hmac_update(&ctx, (const unsigned char *)kPairKeySalt, salt_len);
        mbedtls_md_hmac_update(&ctx, be_blk, sizeof(be_blk));
        mbedtls_md_hmac_finish(&ctx, u);

        uint8_t *t = dk + (block - 1) * 32;
        memcpy(t, u, 32);

        for (uint32_t iter = 1; iter < TC_PAIR_KEY_PBKDF2_ITERS; ++iter) {
            mbedtls_md_hmac_reset(&ctx);
            mbedtls_md_hmac_update(&ctx, u, 32);
            mbedtls_md_hmac_finish(&ctx, u);
            for (int j = 0; j < 32; ++j) {
                t[j] ^= u[j];
            }
        }
    }

    mbedtls_md_free(&ctx);
    memcpy(node_priv_out, dk, 32);
    tc_curve25519_clamp(node_priv_out);

    memcpy(psk_out, dk + 32, 32);
    bool all_zero = true;
    for (int i = 0; i < 32; ++i) {
        if (psk_out[i] != 0) {
            all_zero = false;
            break;
        }
    }
    if (all_zero) {
        psk_out[0] = 1;
    }

    memset(dk, 0, sizeof(dk));
    memset(u, 0, sizeof(u));
    return true;
}

void tc_curve25519_public(const uint8_t priv[32], uint8_t pub_out[32])
{
    uint8_t clamped[32];
    memcpy(clamped, priv, 32);
    tc_curve25519_clamp(clamped);
    x25519_base(pub_out, clamped, 1);
    memset(clamped, 0, sizeof(clamped));
}

void tc_derive_disco_key(const uint8_t node_priv[32],
                         uint8_t disco_priv_out[32],
                         uint8_t disco_pub_out[32])
{
    const mbedtls_md_info_t *md = mbedtls_md_info_from_type(MBEDTLS_MD_SHA256);
    mbedtls_md_hmac(md,
                    node_priv, 32,
                    (const unsigned char *)kDiscoKeyLabel, sizeof(kDiscoKeyLabel) - 1,
                    disco_priv_out);
    tc_curve25519_clamp(disco_priv_out);
    x25519_base(disco_pub_out, disco_priv_out, 1);
}

void tc_addr_for_key(const uint8_t node_pub[32], uint8_t ip6_out[16])
{
    /* Tailscale ULA range fd7a:115c:a1e0::/48 + first 10 bytes of NodePublic. */
    ip6_out[0] = 0xfd;
    ip6_out[1] = 0x7a;
    ip6_out[2] = 0x11;
    ip6_out[3] = 0x5c;
    ip6_out[4] = 0xa1;
    ip6_out[5] = 0xe0;
    memcpy(ip6_out + 6, node_pub, 10);
}

void tc_format_ipv6(const uint8_t ip6[16], char *out, size_t out_size)
{
    if (!out || out_size == 0) {
        return;
    }
    snprintf(out, out_size,
             "%x:%x:%x:%x:%x:%x:%x:%x",
             ((unsigned)ip6[0] << 8) | ip6[1],
             ((unsigned)ip6[2] << 8) | ip6[3],
             ((unsigned)ip6[4] << 8) | ip6[5],
             ((unsigned)ip6[6] << 8) | ip6[7],
             ((unsigned)ip6[8] << 8) | ip6[9],
             ((unsigned)ip6[10] << 8) | ip6[11],
             ((unsigned)ip6[12] << 8) | ip6[13],
             ((unsigned)ip6[14] << 8) | ip6[15]);
}

static size_t base64_encode_impl(const uint8_t *in, size_t in_len,
                                 char *out, size_t out_size,
                                 const char *alphabet, bool pad)
{
    size_t pos = 0;
    size_t i = 0;
    while (i + 3 <= in_len) {
        if (pos + 4 >= out_size) {
            return 0;
        }
        uint32_t v = ((uint32_t)in[i] << 16) | ((uint32_t)in[i + 1] << 8) | in[i + 2];
        out[pos++] = alphabet[(v >> 18) & 0x3F];
        out[pos++] = alphabet[(v >> 12) & 0x3F];
        out[pos++] = alphabet[(v >> 6) & 0x3F];
        out[pos++] = alphabet[v & 0x3F];
        i += 3;
    }
    size_t rem = in_len - i;
    if (rem == 1) {
        if (pos + (pad ? 4 : 2) >= out_size) {
            return 0;
        }
        uint32_t v = (uint32_t)in[i] << 16;
        out[pos++] = alphabet[(v >> 18) & 0x3F];
        out[pos++] = alphabet[(v >> 12) & 0x3F];
        if (pad) {
            out[pos++] = '=';
            out[pos++] = '=';
        }
    } else if (rem == 2) {
        if (pos + (pad ? 4 : 3) >= out_size) {
            return 0;
        }
        uint32_t v = ((uint32_t)in[i] << 16) | ((uint32_t)in[i + 1] << 8);
        out[pos++] = alphabet[(v >> 18) & 0x3F];
        out[pos++] = alphabet[(v >> 12) & 0x3F];
        out[pos++] = alphabet[(v >> 6) & 0x3F];
        if (pad) {
            out[pos++] = '=';
        }
    }
    if (pos >= out_size) {
        return 0;
    }
    out[pos] = '\0';
    return pos;
}

size_t tc_base64_std_encode(const uint8_t *in, size_t in_len, char *out, size_t out_size)
{
    static const char kStdAlphabet[] =
        "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    return base64_encode_impl(in, in_len, out, out_size, kStdAlphabet, true);
}

typedef struct {
    uint8_t *buf;
    size_t cap;
    size_t len;
    bool overflow;
} cbor_writer_t;

static void cbor_put_byte(cbor_writer_t *w, uint8_t b)
{
    if (w->len < w->cap) {
        w->buf[w->len++] = b;
    } else {
        w->overflow = true;
    }
}

static void cbor_put_bytes(cbor_writer_t *w, const uint8_t *data, size_t n)
{
    if (w->len + n <= w->cap) {
        memcpy(w->buf + w->len, data, n);
        w->len += n;
    } else {
        w->overflow = true;
    }
}

static void cbor_put_head(cbor_writer_t *w, uint8_t major, uint64_t val)
{
    uint8_t base = (uint8_t)(major << 5);
    if (val < 24) {
        cbor_put_byte(w, (uint8_t)(base | val));
    } else if (val <= 0xFF) {
        cbor_put_byte(w, (uint8_t)(base | 24));
        cbor_put_byte(w, (uint8_t)val);
    } else if (val <= 0xFFFF) {
        cbor_put_byte(w, (uint8_t)(base | 25));
        cbor_put_byte(w, (uint8_t)(val >> 8));
        cbor_put_byte(w, (uint8_t)(val & 0xFF));
    } else {
        cbor_put_byte(w, (uint8_t)(base | 26));
        cbor_put_byte(w, (uint8_t)(val >> 24));
        cbor_put_byte(w, (uint8_t)(val >> 16));
        cbor_put_byte(w, (uint8_t)(val >> 8));
        cbor_put_byte(w, (uint8_t)(val & 0xFF));
    }
}

static void cbor_put_tstr(cbor_writer_t *w, const char *s)
{
    size_t n = strlen(s);
    cbor_put_head(w, 3, n);
    cbor_put_bytes(w, (const uint8_t *)s, n);
}

static void cbor_put_bstr(cbor_writer_t *w, const uint8_t *data, size_t n)
{
    cbor_put_head(w, 2, n);
    cbor_put_bytes(w, data, n);
}

size_t tc_encode_invite(const uint8_t node_pub[32],
                        const uint8_t disco_pub[32],
                        const uint8_t psk[32],
                        const char *derp_host,
                        uint16_t derp_port,
                        uint16_t stun_port,
                        bool insecure_for_tests,
                        char *out,
                        size_t out_size)
{
    if (!derp_host || !derp_host[0] || !out || out_size < 16) {
        return 0;
    }

    uint8_t cbor_buf[384];
    cbor_writer_t w = { .buf = cbor_buf, .cap = sizeof(cbor_buf), .len = 0, .overflow = false };

    /* wireConnInfo map: "p", "k", "q", "r" */
    cbor_put_head(&w, 5, 4);

    cbor_put_tstr(&w, "p");
    cbor_put_bstr(&w, node_pub, 32);

    cbor_put_tstr(&w, "k");
    cbor_put_bstr(&w, disco_pub, 32);

    cbor_put_tstr(&w, "q");
    cbor_put_bstr(&w, psk, 32);

    /* "r": [ { "N": [ wireNode ] } ] */
    cbor_put_tstr(&w, "r");
    cbor_put_head(&w, 4, 1); /* 1 region */
    cbor_put_head(&w, 5, 1); /* 1 field ("N") */
    cbor_put_tstr(&w, "N");
    cbor_put_head(&w, 4, 1); /* 1 node */

    uint8_t node_fields = 1; /* "h" */
    if (derp_port != 0 && derp_port != 443) node_fields++;
    if (stun_port != 0 && stun_port != 3478) node_fields++;
    if (insecure_for_tests) node_fields++;

    cbor_put_head(&w, 5, node_fields);

    cbor_put_tstr(&w, "h");
    cbor_put_tstr(&w, derp_host);

    if (derp_port != 0 && derp_port != 443) {
        cbor_put_tstr(&w, "d");
        cbor_put_head(&w, 0, derp_port);
    }
    if (stun_port != 0 && stun_port != 3478) {
        cbor_put_tstr(&w, "s");
        cbor_put_head(&w, 0, stun_port);
    }
    if (insecure_for_tests) {
        cbor_put_tstr(&w, "x");
        cbor_put_byte(&w, 0xF5); /* CBOR true */
    }

    if (w.overflow) {
        return 0;
    }

    static const char kUrlAlphabet[] =
        "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
    out[0] = 't';
    out[1] = 'c';
    size_t b64_len = base64_encode_impl(w.buf, w.len, out + 2, out_size - 2, kUrlAlphabet, false);
    if (b64_len == 0) {
        out[0] = '\0';
        return 0;
    }
    return 2 + b64_len;
}
