set(WG_DIR "third_party/wireguard_lwip/src")
set(NACL_DIR "third_party/nacl_box")

set(TAILCAT_SRCS
    "src/tc_cbor_invite.c"
    "src/tc_derp.c"
    "src/tc_engine.c"
    "src/tc_portmap.c"
    "src/tc_upnp.c"
    "${NACL_DIR}/nacl_box.c"
    "${WG_DIR}/crypto.c"
    "${WG_DIR}/wireguard.c"
    "${WG_DIR}/wireguardif.c"
    "${WG_DIR}/wireguard-filter.c"
    "${WG_DIR}/wireguard-platform-esp32.c"
    "${WG_DIR}/crypto/refc/blake2s.c"
    "${WG_DIR}/crypto/refc/chacha20.c"
    "${WG_DIR}/crypto/refc/chacha20poly1305.c"
    "${WG_DIR}/crypto/refc/poly1305-donna.c"
    "${WG_DIR}/crypto/refc/x25519.c"
)

idf_component_register(
    SRCS ${TAILCAT_SRCS}
    INCLUDE_DIRS "include"
    PRIV_INCLUDE_DIRS
        "src"
        "${NACL_DIR}"
        "${WG_DIR}"
        "${WG_DIR}/crypto/refc"
    REQUIRES
        lwip
        mbedtls
        nvs_flash
        esp_timer
        esp_netif
        esp_wifi
        esp_rom
)

set_source_files_properties(
    "${NACL_DIR}/nacl_box.c"
    "${WG_DIR}/crypto/refc/blake2s.c"
    "${WG_DIR}/crypto/refc/chacha20.c"
    "${WG_DIR}/crypto/refc/chacha20poly1305.c"
    "${WG_DIR}/crypto/refc/poly1305-donna.c"
    PROPERTIES COMPILE_OPTIONS "-O2"
)

set_source_files_properties(
    "${WG_DIR}/crypto/refc/x25519.c"
    PROPERTIES COMPILE_OPTIONS "-O2;-Wno-stringop-overread"
)
