#pragma once

/* Controls queries to the Wi-Fi station's IPv4 default gateway. */
typedef enum {
    TC_PORTMAP_OFF,
    TC_PORTMAP_DISCOVER, /* Query capabilities only. */
    TC_PORTMAP_LEASE,    /* Request a temporary lease for the encrypted UDP port. */
} tc_portmap_mode_t;
