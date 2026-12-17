// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package lksdk

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/livekit/protocol/livekit"
	protoLogger "github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils"
	"go.uber.org/zap/zapcore"

	"github.com/livekit/server-sdk-go/v2/signalling"
)

const (
	cConnectTimeoutDefault = 15 * time.Second
	cValidateTimeout       = 3 * time.Second
	cOriginalRegion        = "__original__"
)

// -------------------------------------------

type connectionManagerState int

const (
	connectionManagerStateInitial connectionManagerState = iota
	connectionManagerStateConnected
	connectionManagerStateResuming
	connectionManagerStateReconnecting
	connectionManagerStateClosed
)

func (c connectionManagerState) String() string {
	switch c {
	case connectionManagerStateInitial:
		return "INITIAL"
	case connectionManagerStateConnected:
		return "CONNECTED"
	case connectionManagerStateResuming:
		return "RESUMING"
	case connectionManagerStateReconnecting:
		return "RECONNECTING"
	case connectionManagerStateClosed:
		return "CLOSED"
	default:
		return fmt.Sprintf("UNKNOWN (%d)", c)
	}
}

// -------------------------------------------

type connectionRequestParams struct {
	ctx                    context.Context
	url                    string
	token                  string
	connectParams          signalling.ConnectParams
	disableRegionDiscovery bool
	// preferredRegion is tried before the discovered regions. It is nil when
	// the caller did not set WithPreferredRegion.
	preferredRegion *livekit.RegionInfo
}

// -------------------------------------------

type connectionAttemptParams struct {
	ctx             context.Context
	backoffWait     time.Duration
	region          *livekit.RegionInfo
	token           string
	validateTimeout time.Duration
}

func (c connectionAttemptParams) MarshalLogObject(e zapcore.ObjectEncoder) error {
	deadline, hasDeadline := c.ctx.Deadline()
	if hasDeadline {
		e.AddDuration("ctxDeadline", time.Until(deadline))
	} else {
		e.AddString("ctxDeadline", "not-set")
	}
	e.AddDuration("backoffWait", c.backoffWait)
	e.AddObject("region", protoLogger.Proto(c.region))
	e.AddDuration("validateTimeout", c.validateTimeout)
	return nil
}

// -------------------------------------------

type connectionManager struct {
	mu sync.RWMutex

	log            protoLogger.Logger
	regionProvider *regionURLProvider

	incomingRequestParams connectionRequestParams

	// A refresh can arrive after a recovery attempt has read its ICE servers.
	// Only the revision installed on the peer connections is acknowledged.
	iceRevision        uint64
	appliedICERevision uint64

	token string

	connectedRegion *livekit.RegionInfo

	regionSettings *livekit.RegionSettings

	state connectionManagerState

	// recovering reports whether a recovery (resume/reconnect) worker is currently
	// running. It is guarded by mu, the same lock as state, so that applying a
	// recovery transition and starting/stopping the worker are decided together in
	// a single critical section. The invariant this maintains is: a worker is
	// running if and only if state requires recovery.
	recovering bool
}

func newConnectionManager(regionProvider *regionURLProvider) *connectionManager {
	return &connectionManager{
		log:            logger,
		regionProvider: regionProvider,
		state:          connectionManagerStateInitial,
	}
}

func (c *connectionManager) setLogger(l protoLogger.Logger) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.log = l
}

func (c *connectionManager) setIncomingRequestParams(
	ctx context.Context,
	url string,
	token string,
	connectParams *signalling.ConnectParams,
	disableRegionDiscovery bool,
	preferredRegion *livekit.RegionInfo,
) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.incomingRequestParams = connectionRequestParams{
		ctx:                    ctx,
		url:                    url,
		token:                  token,
		connectParams:          *connectParams,
		disableRegionDiscovery: disableRegionDiscovery,
		preferredRegion:        preferredRegion,
	}
	c.token = token
}

// setICEServers replaces the additional servers and reports whether the caller
// must start the recovery worker.
func (c *connectionManager) setICEServers(servers []*livekit.ICEServer) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.state == connectionManagerStateInitial || c.state == connectionManagerStateClosed {
		return false, ErrNoPeerConnection
	}

	c.incomingRequestParams.connectParams.ICEServers = servers
	c.iceRevision++
	return c.requestRecoveryLocked(false, nil), nil
}

func (c *connectionManager) getConnectParams() signalling.ConnectParams {
	params, _ := c.getConnectParamsWithICERevision()
	return params
}

func (c *connectionManager) getConnectParamsWithICERevision() (signalling.ConnectParams, uint64) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.incomingRequestParams.connectParams, c.iceRevision
}

func (c *connectionManager) markICEApplied(revision uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.appliedICERevision = revision
}

func (c *connectionManager) iceRefreshPending() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.appliedICERevision != c.iceRevision
}

func (c *connectionManager) getConnectTimeout() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.incomingRequestParams.connectParams.ConnectTimeout <= 0 {
		return cConnectTimeoutDefault
	}

	return c.incomingRequestParams.connectParams.ConnectTimeout
}

func (c *connectionManager) setToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.token = token
}

func (c *connectionManager) setConnected(region *livekit.RegionInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Closed is terminal; never transition out of it
	if c.state == connectionManagerStateClosed {
		return
	}

	// reset on connection establishment to ensure region settings in leave request from a
	// previously connected server is not used past its validity,
	//
	// if a resume/reconnect is needed after this, region settings from the newly connected
	// server will be used if the new server provides one in the leave request
	c.regionSettings = nil
	c.connectedRegion = utils.CloneProto(region)
	c.updateState(connectionManagerStateConnected)
}

// setResumed restores the Connected state after a successful resume so the next
// resume starts fresh. It is a no-op unless still Resuming: if a reconnect was
// requested while the resume was in progress, the state is left Reconnecting so
// the pending full reconnect proceeds rather than being clobbered.
func (c *connectionManager) setResumed(region *livekit.RegionInfo) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Closed is terminal; never transition out of it
	if c.state == connectionManagerStateClosed {
		return false
	}

	if c.state != connectionManagerStateResuming {
		return false
	}

	c.regionSettings = nil
	c.connectedRegion = utils.CloneProto(region)
	c.updateState(connectionManagerStateConnected)
	return true
}

func (c *connectionManager) setResuming(regionSettings *livekit.RegionSettings) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.setResumingLocked(regionSettings)
}

func (c *connectionManager) setResumingLocked(regionSettings *livekit.RegionSettings) {
	// Closed is terminal; never transition out of it
	if c.state == connectionManagerStateClosed {
		return
	}

	// if already reconnecting, resuming is a no-op till the reconnect finishes
	if c.state == connectionManagerStateReconnecting {
		return
	}

	// if already resuming, do not take settings that are nil as some internal paths might do a resume without regions
	if c.state == connectionManagerStateResuming {
		if regionSettings != nil {
			c.regionSettings = utils.CloneProto(regionSettings)
		}
		return
	}

	// if not connected, cannot resume, so no-op
	if c.state != connectionManagerStateConnected {
		return
	}

	c.regionSettings = utils.CloneProto(regionSettings)
	c.updateState(connectionManagerStateResuming)
}

func (c *connectionManager) setReconnecting(regionSettings *livekit.RegionSettings) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.setReconnectingLocked(regionSettings)
}

func (c *connectionManager) setReconnectingLocked(regionSettings *livekit.RegionSettings) {
	// Closed is terminal; never transition out of it
	if c.state == connectionManagerStateClosed {
		return
	}

	// during initial connection, a reconnection cannot trigger the reconnect loop
	// to prevent reconnect and initial join running in parallel.
	//
	// POSSIBLE IDEA: record regions if reconnect provided one and reload initial plan and execute,
	// that would need `regionSettings` to be included in the initial plan. One implementation would be something like
	//   - initial plan loaded
	//   - execute plan
	//   - a reconnect with regions happens while executing the plan, regions gets recorded
	//   - if the first plan fails, reload plan with reconnect regions included
	//   - re-execute the new plan
	//   - limit to one reload potentially to keep the initial attempt bounded
	if c.state == connectionManagerStateInitial {
		return
	}

	// reconnecting can trigger internally when a resume fails and that would not have regions,
	// so don't clobber regions list if one was received via leave reconnect
	if c.state == connectionManagerStateReconnecting && regionSettings == nil {
		return
	}
	c.regionSettings = utils.CloneProto(regionSettings)
	c.updateState(connectionManagerStateReconnecting)
}

func (c *connectionManager) isReconnectingState() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.state == connectionManagerStateReconnecting
}

// needsRecoveryLocked reports whether the current state requires a recovery
// worker (i.e. a resume or full reconnect is pending). Caller must hold mu.
func (c *connectionManager) needsRecoveryLocked() bool {
	return c.state == connectionManagerStateResuming || c.state == connectionManagerStateReconnecting
}

// requestRecovery applies the requested recovery transition (resume or full
// reconnect) and reports whether the caller must start a recovery worker. A
// worker is needed only when the resulting state requires recovery and none is
// already running; when one is already running it will act on the updated state.
// The transition and the worker-slot claim are performed under a single lock.
func (c *connectionManager) requestRecovery(fullReconnect bool, regionSettings *livekit.RegionSettings) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.requestRecoveryLocked(fullReconnect, regionSettings)
}

func (c *connectionManager) requestRecoveryLocked(fullReconnect bool, regionSettings *livekit.RegionSettings) bool {
	if fullReconnect {
		c.setReconnectingLocked(regionSettings)
	} else {
		c.setResumingLocked(regionSettings)
	}

	if !c.needsRecoveryLocked() || c.recovering {
		return false
	}
	c.recovering = true
	return true
}

// recoveryWorkerShouldContinue is called by the recovery worker once it has
// settled the connection (state back to Connected). If the state still requires
// recovery it returns true so the worker keeps running; otherwise it releases the
// worker slot and returns false so the worker exits. The state check and the slot
// release are performed under a single lock.
func (c *connectionManager) recoveryWorkerShouldContinue() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Coalesce refreshes that missed the last configuration into one more
	// resume. Never downgrade a pending full reconnect or reopen a closed room.
	if c.state == connectionManagerStateConnected && c.appliedICERevision != c.iceRevision {
		c.setResumingLocked(nil)
	}
	if c.needsRecoveryLocked() {
		return true
	}
	c.recovering = false
	return false
}

// stopRecoveryWorker releases the worker slot unconditionally. Used when the
// worker gives up; a later disconnect can start a new worker via requestRecovery.
func (c *connectionManager) stopRecoveryWorker() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.recovering = false
}

// isRecovering reports whether a recovery worker is currently running.
func (c *connectionManager) isRecovering() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.recovering
}

func (c *connectionManager) setClosed() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.regionSettings = nil
	c.updateState(connectionManagerStateClosed)
}

func (c *connectionManager) updateState(state connectionManagerState) {
	if c.state == state {
		return
	}

	c.log.Infow(
		"connection manager state change",
		"old", c.state,
		"new", state,
		"regionSettings", protoLogger.Proto(c.regionSettings),
		"connectedRegion", protoLogger.Proto(c.connectedRegion),
	)
	c.state = state
}

func (c *connectionManager) currentState() connectionManagerState {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.state
}

func (c *connectionManager) getConnectionPlan() ([]connectionAttemptParams, error) {
	c.mu.RLock()
	if c.incomingRequestParams.url == "" {
		c.mu.RUnlock()
		return nil, errors.New("original url not set")
	}

	state := c.state
	params := connectionPlanParams{
		incomingRequestParams: c.incomingRequestParams,
		regionSettings:        c.regionSettings,
		connectedRegion:       c.connectedRegion,
		token:                 c.token,
		regionURLProvider:     c.regionProvider,
		log:                   c.log,
	}
	c.mu.RUnlock()

	var planner func(params connectionPlanParams) ([]connectionAttemptParams, error)

	switch state {
	case connectionManagerStateInitial:
		planner = getConnectionPlanInitial
	case connectionManagerStateResuming:
		planner = getConnectionPlanResuming
	case connectionManagerStateReconnecting:
		planner = getConnectionPlanReconnecting
	}

	if planner == nil {
		return nil, errors.New("invalid state")
	}

	return planner(params)
}

// -------------------------------------------------------------

type connectionPlanParams struct {
	incomingRequestParams connectionRequestParams
	regionSettings        *livekit.RegionSettings
	connectedRegion       *livekit.RegionInfo
	token                 string

	regionURLProvider *regionURLProvider
	log               protoLogger.Logger
}

func getConnectionPlanInitial(params connectionPlanParams) ([]connectionAttemptParams, error) {
	var discovered []*livekit.RegionInfo
	if !params.incomingRequestParams.disableRegionDiscovery {
		cloudHostname, _ := parseCloudURL(params.incomingRequestParams.url)
		if cloudHostname != "" {
			start := time.Now()
			settings, err := params.regionURLProvider.RegionSettings(cloudHostname, params.token, params.incomingRequestParams.preferredRegion.GetRegion())
			if err != nil {
				// Discovery is best effort. Fall back to the original URL, but make
				// the cost visible: a timeout here adds 2s to the join.
				params.log.Warnw("region discovery failed, using original url", err,
					"cloudHostname", cloudHostname, "duration", time.Since(start))
			} else {
				discovered = settings.GetRegions()
			}
		}
	}

	var regionsToTry []*livekit.RegionInfo
	// The caller's own region goes first. buildConnectionPlan removes the same
	// region from the discovered list.
	if p := usablePreferredRegion(params.log, params.incomingRequestParams.preferredRegion, discovered); p != nil {
		regionsToTry = append(regionsToTry, p)
	}
	regionsToTry = append(regionsToTry, discovered...)

	// add the incoming request URL (i. e. original URL) just in case the region specific options did not work
	regionsToTry = append(regionsToTry, &livekit.RegionInfo{
		Region:   cOriginalRegion,
		Url:      params.incomingRequestParams.url,
		Distance: -1,
	})

	return buildConnectionPlan(params.incomingRequestParams.ctx, regionsToTry, params.token, params.incomingRequestParams.preferredRegion)
}

func getConnectionPlanResuming(params connectionPlanParams) ([]connectionAttemptParams, error) {
	var regionsToTry []*livekit.RegionInfo
	if params.regionSettings != nil {
		// server sent list if available, the first entry should match the connected region
		if params.connectedRegion != nil {
			regions := params.regionSettings.GetRegions()
			if len(regions) > 0 && regions[0].Url != params.connectedRegion.Url {
				params.log.Infow(
					"first region in settings does not match connected region for resume",
					"firstRegion", protoLogger.Proto(regions[0]),
					"connectedRegion", protoLogger.Proto(params.connectedRegion),
				)
			}
		}

		// server sent list via LeaveRequest, try those
		regionsToTry = append(regionsToTry, params.regionSettings.GetRegions()...)
	} else {
		// no server sent list, try the connected url again
		if params.connectedRegion != nil {
			regionsToTry = append(regionsToTry, params.connectedRegion)
		}
	}

	// add the incoming request URL (i. e. original URL) just in case the region specific options did not work
	regionsToTry = append(regionsToTry, &livekit.RegionInfo{
		Region:   cOriginalRegion,
		Url:      params.incomingRequestParams.url,
		Distance: -1,
	})

	return buildConnectionPlan(context.Background(), regionsToTry, params.token, nil)
}

func getConnectionPlanReconnecting(params connectionPlanParams) ([]connectionAttemptParams, error) {
	var regionsToTry []*livekit.RegionInfo
	if params.regionSettings != nil {
		// server sent list via LeaveRequest, try those
		regionsToTry = append(regionsToTry, params.regionSettings.GetRegions()...)
	} else {
		// no server sent list, try the connected url again
		if params.connectedRegion != nil {
			regionsToTry = append(regionsToTry, params.connectedRegion)
		}
	}

	// layer on region provider regions if enabled
	var discovered []*livekit.RegionInfo
	if !params.incomingRequestParams.disableRegionDiscovery {
		cloudHostname, _ := parseCloudURL(params.incomingRequestParams.url)
		if cloudHostname != "" {
			start := time.Now()
			settings, err := params.regionURLProvider.RegionSettings(cloudHostname, params.token, params.incomingRequestParams.preferredRegion.GetRegion())
			if err != nil {
				// Discovery is best effort. Fall back to the regions already
				// collected, but make a slow or failed fetch visible.
				params.log.Warnw("region discovery failed, using known regions", err,
					"cloudHostname", cloudHostname, "duration", time.Since(start))
			} else {
				discovered = settings.GetRegions()
			}
		}
	}

	// The server-sent list and the connected region stay first. The caller's
	// own region comes before the discovered regions.
	if p := usablePreferredRegion(params.log, params.incomingRequestParams.preferredRegion, discovered); p != nil {
		regionsToTry = append(regionsToTry, p)
	}
	regionsToTry = append(regionsToTry, discovered...)

	// add the incoming request URL (i. e. original URL) just in case the region specific options did not work
	regionsToTry = append(regionsToTry, &livekit.RegionInfo{
		Region:   cOriginalRegion,
		Url:      params.incomingRequestParams.url,
		Distance: -1,
	})

	return buildConnectionPlan(context.Background(), regionsToTry, params.token, params.incomingRequestParams.preferredRegion)
}

// usablePreferredRegion returns preferred, or nil if discovery returned regions
// and preferred is not one of them. Discovery lists only the regions that the
// project can use, so this skips a region that the server would refuse, for
// example for a project pinned to other regions. Discovery ranks the regions
// near preferred, so the list has preferred if the project can use it.
func usablePreferredRegion(log protoLogger.Logger, preferred *livekit.RegionInfo, discovered []*livekit.RegionInfo) *livekit.RegionInfo {
	if preferred == nil || len(discovered) == 0 {
		return preferred
	}
	names := make([]string, 0, len(discovered))
	for _, r := range discovered {
		if r.GetRegion() == preferred.GetRegion() {
			return preferred
		}
		names = append(names, r.GetRegion())
	}
	log.Debugw("skipping preferred region, not in discovered regions",
		"preferredRegion", preferred.GetRegion(), "discoveredRegions", names)
	return nil
}

// buildConnectionPlan removes duplicate regions by name. An entry with the
// name of preferred but a different host is kept, so a wrong preferred URL
// does not hide the discovered URL for that region.
func buildConnectionPlan(ctx context.Context, regionsToTry []*livekit.RegionInfo, token string, preferred *livekit.RegionInfo) ([]connectionAttemptParams, error) {
	seen := make(map[string]bool, len(regionsToTry))
	dedupedRegions := make([]*livekit.RegionInfo, 0, len(regionsToTry))
	for _, region := range regionsToTry {
		key := region.Region
		if preferred != nil && region.Region == preferred.Region {
			if host := urlHost(region.Url); host != urlHost(preferred.Url) {
				key += "\x00" + host
			}
		}
		if !seen[key] {
			seen[key] = true
			dedupedRegions = append(dedupedRegions, region)
		}
	}

	var plan []connectionAttemptParams
	for idx, region := range dedupedRegions {
		backoffWait := time.Duration(0)
		if idx != 0 {
			backoffWait = time.Duration(1<<min(idx-1, 6)) * 100 * time.Millisecond // max 6.4 seconds
		}

		plan = append(plan, connectionAttemptParams{
			ctx:             ctx,
			backoffWait:     backoffWait,
			region:          region,
			token:           token,
			validateTimeout: cValidateTimeout,
		})
	}
	return plan, nil
}

// urlHost returns the lower-case host of rawURL, or rawURL if it does not
// parse.
func urlHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return rawURL
	}
	return strings.ToLower(u.Hostname())
}
