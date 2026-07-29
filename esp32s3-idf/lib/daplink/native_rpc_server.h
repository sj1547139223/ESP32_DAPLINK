#pragma once

namespace native_rpc_server {

/// Start LAN-native Debug RPC (3244) and Flash RPC (3245) listeners.
void start();

/// Poll non-blocking listeners and process complete length-prefixed frames.
void poll();

} // namespace native_rpc_server
