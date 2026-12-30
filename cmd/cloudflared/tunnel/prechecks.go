package tunnel

import (
	"context"
	"crypto/tls"
	"maps"
	"sync"

	"github.com/rs/zerolog"

	"github.com/cloudflare/cloudflared/cmd/cloudflared/cliutil"
	"github.com/cloudflare/cloudflared/connection"
	"github.com/cloudflare/cloudflared/diagnostic"
	"github.com/cloudflare/cloudflared/prechecks"
	"github.com/cloudflare/cloudflared/supervisor"
)

// scheduleStartupPrechecks starts diagnostics as soon as the tunnel's TLS
// settings are ready. Call it from the daemon goroutine tracked by wg so both
// the immediate path and the bootstrap hook can add work during startup.
func scheduleStartupPrechecks(
	ctx context.Context,
	wg *sync.WaitGroup,
	tunnelConfig *supervisor.TunnelConfig,
	protocolOverride string,
	log *zerolog.Logger,
	reports *diagnostic.PrecheckReportStore,
) supervisor.StartPrechecksFunc {
	snapshot := tunnelConfig.ClientConfig.ConnectionFeaturesSnapshot()
	if tunnelConfig.NoPrechecks || snapshot.SkipPrechecks {
		return nil
	}

	config := prechecks.Config{
		Region:           tunnelConfig.Region,
		IPVersion:        tunnelConfig.EdgeIPVersion,
		EdgeBindAddr:     tunnelConfig.EdgeBindAddr,
		QUICConfig:       tunnelConfig.QUICConfigOptions(),
		EdgeAddrs:        tunnelConfig.EdgeAddrs,
		ProtocolOverride: protocolOverride,
	}
	dialers := prechecks.RunDialers{
		DNSResolver:      &prechecks.EdgeDNSResolver{Log: log},
		TCPDialer:        &prechecks.EdgeTCPDialer{},
		QUICDialer:       &prechecks.EdgeQUICDialer{},
		ManagementDialer: &prechecks.NetManagementDialer{},
	}
	launch := func(edgeTLS map[connection.Protocol]*tls.Config, probeServerName string) {
		if ctx.Err() != nil {
			return
		}
		cfg := config
		cfg.EdgeTLSConfigs = edgeTLS
		cfg.ProbeServerName = probeServerName
		wg.Go(func() {
			report := prechecks.Run(ctx, "", cfg, snapshot.PostQuantum, log, dialers)
			cliutil.LogTable(log, report.String(), "CONNECTIVITY PRE-CHECKS")
			report.LogEvent(log)
			reports.Set(report)
		})
	}
	if tunnelConfig.ShouldBootstrap() {
		return func(result supervisor.StartupBootstrapResult) {
			launch(result.EdgeTLSConfigs, result.ProbeServerName)
		}
	}

	// Legacy diagnostics can report failures in the daemon's edge discovery.
	launch(maps.Clone(tunnelConfig.EdgeTLSConfigs), "")
	return nil
}
