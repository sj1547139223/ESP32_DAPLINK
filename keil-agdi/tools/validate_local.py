"""Run the complete PC-only AGDI validation without ESP32 hardware."""

from __future__ import annotations

import os
import pathlib
import subprocess
import threading

from debug_rpc_client import (
    CMD_CLEAR_BREAKPOINT,
    CMD_READ_MEMORY,
    CMD_SET_BREAKPOINT,
    CMD_WRITE_MEMORY,
    CMD_WRITE_REGISTERS,
)
from mock_remote_probe import MockProbeServer, run_self_test
from mock_flash_service import MockFlashServer, STATE_COMPLETE


def main():
    os.environ["ESP_DAP_FORCE_LAN_HOST"] = "127.0.0.1"
    os.environ["ESP_DAP_FORCE_DEBUG_PORT"] = "33244"
    os.environ["ESP_DAP_FORCE_FLASH_PORT"] = "33245"
    repo = pathlib.Path(__file__).resolve().parents[2]
    smoke = repo / "keil-agdi" / "build" / "agdi_rpc_smoke.exe"
    flash_smoke = repo / "keil-agdi" / "build" / "flash_rpc_smoke.exe"
    dll = repo / "keil-agdi" / "dist" / "EspDapAgdi.dll"

    run_self_test()
    server = MockProbeServer(("127.0.0.1", 33244))
    flash_server = MockFlashServer(("127.0.0.1", 33245))
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    flash_thread = threading.Thread(target=flash_server.serve_forever, daemon=True)
    thread.start()
    flash_thread.start()
    try:
        subprocess.run([str(smoke), str(dll)], check=True, cwd=repo / "keil-agdi")
        subprocess.run([str(flash_smoke)], check=True, cwd=repo / "keil-agdi")
        counts = server.target.command_counts
        # The transport moves 2 KiB per memory RPC and prefetches the cached
        # working set after every halt, so the 1500-byte pattern needs one
        # write while the read side issues one or more line fetches. Extra
        # writes come from DHCSR step conditioning and DBGMCU watchdog freeze.
        assert counts[CMD_WRITE_MEMORY] >= 3, counts
        assert counts[CMD_READ_MEMORY] >= 1, counts
        assert counts[CMD_WRITE_REGISTERS] == 2, counts
        assert counts[CMD_SET_BREAKPOINT] == 2, counts
        assert counts[CMD_CLEAR_BREAKPOINT] == 2, counts
        assert flash_server.flash.state == STATE_COMPLETE
        assert len(flash_server.flash.final_image) == 39584
        assert flash_server.flash.stats["verify_ops"] == 1
        assert len(flash_server.flash.algorithm_cache) == 1
        assert flash_server.flash.algorithm_cache_misses == 1
        assert flash_server.flash.algorithm_cache_hits == 1
        assert flash_server.flash.image_cache_misses == 1
        assert flash_server.flash.image_cache_hits == 1
        assert flash_server.flash.clock_hz == 8_000_000
    finally:
        server.shutdown()
        server.server_close()
        flash_server.shutdown()
        flash_server.server_close()
    print("PASS: local AGDI validation complete")


if __name__ == "__main__":
    main()
