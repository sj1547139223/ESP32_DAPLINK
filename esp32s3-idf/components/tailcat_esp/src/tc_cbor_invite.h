#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Derive Tailcat disco keypair deterministically from WireGuard node private key:
 * HMAC-SHA256(key = node_priv, msg = "github.com/tailscale/tailcat disco key v1"),
 * clamped for Curve25519, plus public key via X25519 base point. */
void tc_derive_disco_key(const uint8_t node_priv[32],
                         uint8_t disco_priv_out[32],
                         uint8_t disco_pub_out[32]);

/* Derive Curve25519 public key from 32-byte private key (clamps copy internally). */
void tc_curve25519_public(const uint8_t priv[32], uint8_t pub_out[32]);

/* Clamp a 32-byte random buffer into a canonical Curve25519 private key. */
void tc_curve25519_clamp(uint8_t priv[32]);

/* Deterministically derive WireGuard node private key and 256-bit PSK from a
 * user-chosen pairing passphrase (PBKDF2-HMAC-SHA256, 16384 iterations,
 * salt "esp32-daplink/tailcat/pair-key/v1"). Leading/trailing ASCII whitespace
 * is trimmed; requires trimmed length >= 6. Returns true on success. */
bool tc_derive_keys_from_pair_key(const char *pair_key,
                                  uint8_t node_priv_out[32],
                                  uint8_t psk_out[32]);

/* Compute Tailcat synthetic IPv6 ULA: fd7a:115c:a1e0::/48 + node_pub[0..9]. */
void tc_addr_for_key(const uint8_t node_pub[32], uint8_t ip6_out[16]);

/* Format a 16-byte IPv6 address into a compact human-readable string. */
void tc_format_ipv6(const uint8_t ip6[16], char *out, size_t out_size);

/* Encode standard Base64 (with '=' padding, for wireguardif API). */
size_t tc_base64_std_encode(const uint8_t *in, size_t in_len, char *out, size_t out_size);

/* Encode a self-contained Tailcat invite address ("tc" + RawURLEncoding(CBOR(wireConnInfo))).
 * Compatible with official github.com/tailscale/tailcat ParseAddr().
 * Returns output string length (excluding NUL), or 0 on error. */
size_t tc_encode_invite(const uint8_t node_pub[32],
                        const uint8_t disco_pub[32],
                        const uint8_t psk[32],
                        const char *derp_host,
                        uint16_t derp_port,
                        uint16_t stun_port,
                        bool insecure_for_tests,
                        char *out,
                        size_t out_size);

#ifdef __cplusplus
}
#endif
