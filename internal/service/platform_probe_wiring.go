package service

import (
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/probe"
)

// ------------------------------------------------------------------
// Platform-level secondary probe: ProbeManager wiring.
//
// The probe manager is built before the ControlPlaneService (main.go builds the
// topology runtime first, app_runtime.go then builds the service), so the
// service-owned hooks are installed afterwards through SetPlatformProbeHooks
// rather than through probe.ProbeConfig.
//
// The hooks are reached through an optional interface so this package keeps
// compiling against a probe layer without Platform-probe support; in that case
// WirePlatformProbeScan reports false and the feature stays dormant, leaving
// Platform behavior identical to before the feature existed.
// ------------------------------------------------------------------

// platformProbeHooks is the probe side of the wiring contract.
type platformProbeHooks interface {
	SetPlatformProbeHooks(
		scan func(),
		lookup func(platformID string) (probe.PlatformProbeSpec, bool),
		dirty func(platformID string, h node.Hash),
	)
	EnqueuePlatformProbe(h node.Hash, platformID string)
}

// WirePlatformProbeScan installs every Platform-level probe hook the service
// owns into the probe manager.
//
// Call it once after both the ControlPlaneService and its ProbeManager exist (see
// cmd/resin/app_runtime.go). It reports whether the hooks were installed; a probe
// manager without Platform-probe support is not an error, it only means the
// feature is off.
func (s *ControlPlaneService) WirePlatformProbeScan() bool {
	if s == nil || s.ProbeMgr == nil {
		return false
	}
	hooks, ok := any(s.ProbeMgr).(platformProbeHooks)
	if !ok {
		return false
	}
	hooks.SetPlatformProbeHooks(s.scanPlatformProbes, s.LookupPlatformProbe, s.NotifyPlatformProbeDirty)
	s.platformProbeEnqueue = func(h node.Hash, platformID string) bool {
		hooks.EnqueuePlatformProbe(h, platformID)
		return true
	}
	return true
}

// LookupPlatformProbe resolves a Platform ID into the probe settings the probe
// manager executes, keeping the probe package free of model.Platform.
//
// A Platform that no longer exists, or that has the secondary probe disabled,
// reports ok=false; an already-queued task for it is then dropped by the probe
// worker instead of probing with stale settings.
func (s *ControlPlaneService) LookupPlatformProbe(platformID string) (probe.PlatformProbeSpec, bool) {
	if s == nil || s.Pool == nil || platformID == "" {
		return probe.PlatformProbeSpec{}, false
	}
	plat, ok := s.Pool.GetPlatform(platformID)
	if !ok || plat == nil || !plat.ProbeEnabled {
		return probe.PlatformProbeSpec{}, false
	}
	return probe.PlatformProbeSpec{
		ID:          plat.ID,
		URL:         plat.ProbeURL,
		Method:      plat.ProbeMethod,
		Body:        plat.ProbeBody,
		MaxFailures: plat.ProbeMaxFailures,
		CodeAllow:   append([]int(nil), plat.ProbeCodeAllow...),
		CodeDeny:    append([]int(nil), plat.ProbeCodeDeny...),
	}, true
}

// NotifyPlatformProbeDirty re-evaluates a single node for one Platform after a
// Platform probe attempt.
//
// It deliberately avoids the pool-wide NotifyNodeDirty: a Platform probe result
// only changes that one Platform's view, so re-evaluating every Platform on every
// probe would multiply the cost by the Platform count for no benefit.
func (s *ControlPlaneService) NotifyPlatformProbeDirty(platformID string, h node.Hash) {
	if s == nil || s.Pool == nil {
		return
	}
	plat, ok := s.Pool.GetPlatform(platformID)
	if !ok || plat == nil {
		return
	}
	getEntry := func(hash node.Hash) (*node.NodeEntry, bool) {
		return s.Pool.GetEntry(hash)
	}
	plat.NotifyDirty(h, getEntry, s.Pool.MakeSubLookup(), s.geoLookupFunc())
}
