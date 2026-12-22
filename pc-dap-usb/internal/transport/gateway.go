package transport

import (
	"errors"
	"sync"

	"tailscale.com/feature/buildfeatures"
	"tailscale.com/net/netmon"
	"tailscale.com/net/portmapper"
	"tailscale.com/net/portmapper/portmappertype"
	"tailscale.com/types/logger"
	"tailscale.com/util/eventbus"
)

// EnableGatewayPortMapping enables PCP and NAT-PMP on the system-selected
// default gateway. Call before creating a Tailcat client in this process.
func EnableGatewayPortMapping() error {
	return registerGatewayMapper()
}

var registerGatewayMapper = sync.OnceValue(func() error {
	if !buildfeatures.HasPortMapper {
		return errors.New("this build omits gateway port mapping")
	}
	if _, ok := portmappertype.HookNewPortMapper.GetOk(); ok {
		return errors.New("another port mapper is already registered")
	}
	portmappertype.HookNewPortMapper.Set(newGatewayMapper)
	return nil
})

func newGatewayMapper(logf logger.Logf, bus *eventbus.Bus, monitor *netmon.Monitor, _ func() bool, onlyTCP443 func() bool) portmappertype.Client {
	client := portmapper.NewClient(portmapper.Config{
		EventBus: bus,
		Logf:     logf,
		NetMon:   monitor,
		DebugKnobs: &portmapper.DebugKnobs{
			DisableAll:      onlyTCP443,
			DisableUPnPFunc: func() bool { return true },
		},
	})
	client.SetGatewayLookupFunc(monitor.GatewayAndSelfIP)
	return client
}
