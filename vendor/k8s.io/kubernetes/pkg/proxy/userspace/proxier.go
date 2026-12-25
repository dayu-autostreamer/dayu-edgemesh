/*
Copyright 2014 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package userspace

import (
	"errors"
	"fmt"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	libcontaineruserns "github.com/opencontainers/runc/libcontainer/userns"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	servicehelper "k8s.io/cloud-provider/service/helpers"
	"k8s.io/klog/v2"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/proxy"
	"k8s.io/kubernetes/pkg/proxy/config"
	utilproxy "k8s.io/kubernetes/pkg/proxy/util"
	"k8s.io/kubernetes/pkg/util/async"
	"k8s.io/kubernetes/pkg/util/conntrack"
	"k8s.io/kubernetes/pkg/util/iptables"
	utilexec "k8s.io/utils/exec"
	netutils "k8s.io/utils/net"
)

type portal struct {
	ip         net.IP
	port       int
	isExternal bool
}

// ServiceInfo contains information and state for a particular proxied service
type ServiceInfo struct {
	// Timeout is the read/write timeout (used for UDP connections)
	Timeout time.Duration
	// ActiveClients is the cache of active UDP clients being proxied by this proxy for this service
	ActiveClients *ClientCache

	isAliveAtomic       int32 // Only access this with atomic ops
	portal              portal
	protocol            v1.Protocol
	proxyPort           int
	socket              ProxySocket
	nodePort            int
	loadBalancerStatus  v1.LoadBalancerStatus
	sessionAffinityType v1.ServiceAffinity
	stickyMaxAgeSeconds int
	serviceUID          types.UID
	managed             bool
	teardownPending     bool
	teardownRetry       retryDeadline
	portalClosed        bool
	socketClosed        bool
	proxyPortReleased   bool
	removeLoadBalancer  bool
	// Deprecated, but required for back-compat (including e2e)
	externalIPs []string

	// isStartedAtomic is set to non-zero when the service's socket begins
	// accepting requests. Used in testcases. Only access this with atomic ops.
	isStartedAtomic int32
	// isFinishedAtomic is set to non-zero when the service's socket shuts
	// down. Used in testcases. Only access this with atomic ops.
	isFinishedAtomic int32
}

func (info *ServiceInfo) setStarted() {
	atomic.StoreInt32(&info.isStartedAtomic, 1)
}

func (info *ServiceInfo) IsStarted() bool {
	return atomic.LoadInt32(&info.isStartedAtomic) != 0
}

func (info *ServiceInfo) setFinished() {
	atomic.StoreInt32(&info.isFinishedAtomic, 1)
}

func (info *ServiceInfo) IsFinished() bool {
	return atomic.LoadInt32(&info.isFinishedAtomic) != 0
}

func (info *ServiceInfo) setAlive(b bool) {
	var i int32
	if b {
		i = 1
	}
	atomic.StoreInt32(&info.isAliveAtomic, i)
}

func (info *ServiceInfo) IsAlive() bool {
	return atomic.LoadInt32(&info.isAliveAtomic) != 0
}

func logTimeout(err error) bool {
	if e, ok := err.(net.Error); ok {
		if e.Timeout() {
			klog.V(3).InfoS("Connection to endpoint closed due to inactivity")
			return true
		}
	}
	return false
}

// ProxySocketFunc is a function which constructs a ProxySocket from a protocol, ip, and port
type ProxySocketFunc func(protocol v1.Protocol, ip net.IP, port int) (ProxySocket, error)

const numBurstSyncs int = 2

type serviceChange struct {
	current  *v1.Service
	previous *v1.Service
}

// A failed port is independent of the informer change stream. Only keep the
// binding identity and deadline here. The next attempt reads desiredServices.
type serviceRetry struct {
	uid            types.UID
	port, nodePort int32
	protocol       v1.Protocol
	retryDeadline
}

type retryDeadline struct {
	delay time.Duration
	at    time.Time
}

type serviceChangeEntry struct {
	name   types.NamespacedName
	change *serviceChange
}

type NamespaceExistsFunc func(namespace string) bool
type ServiceExistsFunc func(service proxy.ServicePortName) bool
type ServiceUIDExistsFunc func(service proxy.ServicePortName, uid types.UID) bool
type ManagedServiceFunc func(service *v1.Service) bool
type ServicePendingFunc func(service proxy.ServicePortName, serviceUID types.UID)
type ServiceAppliedFunc func(service proxy.ServicePortName, serviceUID types.UID, applied bool)
type ServiceRemovedFunc func(service proxy.ServicePortName, serviceUID types.UID)

// Interface for async runner; abstracted for testing
type asyncRunnerInterface interface {
	Run()
	RetryAfter(time.Duration)
	Loop(<-chan struct{})
}

// Proxier is a simple proxy for TCP connections between a localhost:lport
// and services that provide the actual implementations.
type Proxier struct {
	// EndpointSlice support has not been added for this proxier yet.
	config.NoopEndpointSliceHandler
	// TODO(imroc): implement node handler for userspace proxier.
	config.NoopNodeHandler

	loadBalancer     LoadBalancer
	mu               sync.Mutex // serializes reconciliation, serviceMap and retries
	serviceMap       map[proxy.ServicePortName]*ServiceInfo
	serviceRetries   map[proxy.ServicePortName]serviceRetry
	now              func() time.Time
	nextFullSync     time.Time
	forceFullSync    bool
	portalRetry      retryDeadline
	syncPeriod       time.Duration
	minSyncPeriod    time.Duration
	udpIdleTimeout   time.Duration
	portMapMutex     sync.Mutex
	portMap          map[portMapKey]*portMapValue
	listenIP         net.IP
	iptables         iptables.Interface
	hostIP           net.IP
	localAddrs       netutils.IPSet
	proxyPorts       PortAllocator
	makeProxySocket  ProxySocketFunc
	exec             utilexec.Interface
	namespaceExists  NamespaceExistsFunc
	serviceExists    ServiceExistsFunc
	serviceUIDExists ServiceUIDExistsFunc
	managedService   ManagedServiceFunc
	servicePending   ServicePendingFunc
	serviceApplied   ServiceAppliedFunc
	serviceRemoved   ServiceRemovedFunc
	// endpointsSynced and servicesSynced are set to 1 when the corresponding
	// objects are synced after startup. This is used to avoid updating iptables
	// with some partial data after kube-proxy restart.
	endpointsSynced int32
	servicesSynced  int32
	initialized     int32
	// protects serviceChanges
	serviceChangesLock sync.Mutex
	serviceChanges     map[types.NamespacedName]*serviceChange // map of service changes
	desiredServices    map[types.NamespacedName]*v1.Service
	syncRunner         asyncRunnerInterface // governs calls to syncProxyRules

	stopChan chan struct{}
}

// assert Proxier is a proxy.Provider
var _ proxy.Provider = &Proxier{}

// A key for the portMap.  The ip has to be a string because slices can't be map
// keys.
type portMapKey struct {
	ip       string
	port     int
	protocol v1.Protocol
}

func (k *portMapKey) String() string {
	return fmt.Sprintf("%s/%s", net.JoinHostPort(k.ip, strconv.Itoa(k.port)), k.protocol)
}

// A value for the portMap
type portMapValue struct {
	owner  proxy.ServicePortName
	info   *ServiceInfo
	socket interface {
		Close() error
	}
}

var (
	// Only a conflict on a fixed service binding waits for maintenance.
	// An internal proxy listener can try another port on its next attempt.
	errPortInUse = fmt.Errorf("service port in use: %w", syscall.EADDRINUSE)

	// ErrProxyOnLocalhost is returned by NewProxier if the user requests a proxier on
	// the loopback address. May be checked for by callers of NewProxier to know whether
	// the caller provided invalid input.
	ErrProxyOnLocalhost = fmt.Errorf("cannot proxy on localhost")
)

// NewProxier returns a new Proxier given a LoadBalancer and an address on
// which to listen.  Because of the iptables logic, It is assumed that there
// is only a single Proxier active on a machine. An error will be returned if
// the proxier cannot be started due to an invalid ListenIP (loopback) or
// if iptables fails to update or acquire the initial lock. Once a proxier is
// created, it will keep iptables up to date in the background and will not
// terminate if a particular iptables call fails.
func NewProxier(loadBalancer LoadBalancer, listenIP net.IP, iptables iptables.Interface, exec utilexec.Interface, pr utilnet.PortRange, syncPeriod, minSyncPeriod, udpIdleTimeout time.Duration, nodePortAddresses []string) (*Proxier, error) {
	return NewCustomProxier(loadBalancer, listenIP, iptables, exec, pr, syncPeriod, minSyncPeriod, udpIdleTimeout, nodePortAddresses, newProxySocket)
}

// NewCustomProxier functions similarly to NewProxier, returning a new Proxier
// for the given LoadBalancer and address.  The new proxier is constructed using
// the ProxySocket constructor provided, however, instead of constructing the
// default ProxySockets.
func NewCustomProxier(loadBalancer LoadBalancer, listenIP net.IP, iptables iptables.Interface, exec utilexec.Interface, pr utilnet.PortRange, syncPeriod, minSyncPeriod, udpIdleTimeout time.Duration, nodePortAddresses []string, makeProxySocket ProxySocketFunc) (*Proxier, error) {
	if listenIP.Equal(localhostIPv4) || listenIP.Equal(localhostIPv6) {
		return nil, ErrProxyOnLocalhost
	}

	// If listenIP is given, assume that is the intended host IP.  Otherwise
	// try to find a suitable host IP address from network interfaces.
	var err error
	hostIP := listenIP
	if hostIP.Equal(net.IPv4zero) || hostIP.Equal(net.IPv6zero) {
		hostIP, err = utilnet.ChooseHostInterface()
		if err != nil {
			return nil, fmt.Errorf("failed to select a host interface: %v", err)
		}
	}

	err = setRLimit(64 * 1000)
	if err != nil {
		if utilfeature.DefaultFeatureGate.Enabled(kubefeatures.KubeletInUserNamespace) && libcontaineruserns.RunningInUserNS() {
			klog.V(2).InfoS("Failed to set open file handler limit to 64000 (running in UserNS, ignoring)", "err", err)
		} else {
			return nil, fmt.Errorf("failed to set open file handler limit to 64000: %w", err)
		}
	}

	proxyPorts := newPortAllocator(pr)

	klog.V(2).InfoS("Setting proxy IP and initializing iptables", "ip", hostIP)
	return createProxier(loadBalancer, listenIP, iptables, exec, hostIP, proxyPorts, syncPeriod, minSyncPeriod, udpIdleTimeout, makeProxySocket)
}

func createProxier(loadBalancer LoadBalancer, listenIP net.IP, iptables iptables.Interface, exec utilexec.Interface, hostIP net.IP, proxyPorts PortAllocator, syncPeriod, minSyncPeriod, udpIdleTimeout time.Duration, makeProxySocket ProxySocketFunc) (*Proxier, error) {
	// convenient to pass nil for tests..
	if proxyPorts == nil {
		proxyPorts = newPortAllocator(utilnet.PortRange{})
	}
	// Set up the iptables foundations we need.
	if err := iptablesInit(iptables); err != nil {
		return nil, fmt.Errorf("failed to initialize iptables: %v", err)
	}
	// Flush old iptables rules (since the bound ports will be invalid after a restart).
	// When OnUpdate() is first called, the rules will be recreated.
	if err := iptablesFlush(iptables); err != nil {
		return nil, fmt.Errorf("failed to flush iptables: %v", err)
	}
	proxier := &Proxier{
		loadBalancer:    loadBalancer,
		serviceMap:      make(map[proxy.ServicePortName]*ServiceInfo),
		serviceChanges:  make(map[types.NamespacedName]*serviceChange),
		desiredServices: make(map[types.NamespacedName]*v1.Service),
		serviceRetries:  make(map[proxy.ServicePortName]serviceRetry),
		now:             time.Now,
		portMap:         make(map[portMapKey]*portMapValue),
		syncPeriod:      syncPeriod,
		minSyncPeriod:   minSyncPeriod,
		udpIdleTimeout:  udpIdleTimeout,
		listenIP:        listenIP,
		iptables:        iptables,
		hostIP:          hostIP,
		proxyPorts:      proxyPorts,
		makeProxySocket: makeProxySocket,
		exec:            exec,
		stopChan:        make(chan struct{}),
	}
	klog.V(3).InfoS("Record sync param", "minSyncPeriod", minSyncPeriod, "syncPeriod", syncPeriod, "burstSyncs", numBurstSyncs)
	proxier.syncRunner = async.NewBoundedFrequencyRunner("userspace-proxy-sync-runner", proxier.syncProxyRules, minSyncPeriod, syncPeriod, numBurstSyncs)
	return proxier, nil
}

// CleanupLeftovers removes all iptables rules and chains created by the Proxier
// It returns true if an error was encountered. Errors are logged.
func CleanupLeftovers(ipt iptables.Interface) (encounteredError bool) {
	// NOTE: Warning, this needs to be kept in sync with the userspace Proxier,
	// we want to ensure we remove all of the iptables rules it creates.
	// Currently they are all in iptablesInit()
	// Delete Rules first, then Flush and Delete Chains
	args := []string{"-m", "comment", "--comment", "handle ClusterIPs; NOTE: this must be before the NodePort rules"}
	if err := ipt.DeleteRule(iptables.TableNAT, iptables.ChainOutput, append(args, "-j", string(iptablesHostPortalChain))...); err != nil {
		if !iptables.IsNotFoundError(err) {
			klog.ErrorS(err, "Error removing userspace rule")
			encounteredError = true
		}
	}
	if err := ipt.DeleteRule(iptables.TableNAT, iptables.ChainPrerouting, append(args, "-j", string(iptablesContainerPortalChain))...); err != nil {
		if !iptables.IsNotFoundError(err) {
			klog.ErrorS(err, "Error removing userspace rule")
			encounteredError = true
		}
	}
	args = []string{"-m", "addrtype", "--dst-type", "LOCAL"}
	args = append(args, "-m", "comment", "--comment", "handle service NodePorts; NOTE: this must be the last rule in the chain")
	if err := ipt.DeleteRule(iptables.TableNAT, iptables.ChainOutput, append(args, "-j", string(iptablesHostNodePortChain))...); err != nil {
		if !iptables.IsNotFoundError(err) {
			klog.ErrorS(err, "Error removing userspace rule")
			encounteredError = true
		}
	}
	if err := ipt.DeleteRule(iptables.TableNAT, iptables.ChainPrerouting, append(args, "-j", string(iptablesContainerNodePortChain))...); err != nil {
		if !iptables.IsNotFoundError(err) {
			klog.ErrorS(err, "Error removing userspace rule")
			encounteredError = true
		}
	}
	args = []string{"-m", "comment", "--comment", "Ensure that non-local NodePort traffic can flow"}
	if err := ipt.DeleteRule(iptables.TableFilter, iptables.ChainInput, append(args, "-j", string(iptablesNonLocalNodePortChain))...); err != nil {
		if !iptables.IsNotFoundError(err) {
			klog.ErrorS(err, "Error removing userspace rule")
			encounteredError = true
		}
	}

	// flush and delete chains.
	tableChains := map[iptables.Table][]iptables.Chain{
		iptables.TableNAT:    {iptablesContainerPortalChain, iptablesHostPortalChain, iptablesHostNodePortChain, iptablesContainerNodePortChain},
		iptables.TableFilter: {iptablesNonLocalNodePortChain},
	}
	for table, chains := range tableChains {
		for _, c := range chains {
			// flush chain, then if successful delete, delete will fail if flush fails.
			if err := ipt.FlushChain(table, c); err != nil {
				if !iptables.IsNotFoundError(err) {
					klog.ErrorS(err, "Error flushing userspace chain")
					encounteredError = true
				}
			} else {
				if err = ipt.DeleteChain(table, c); err != nil {
					if !iptables.IsNotFoundError(err) {
						klog.ErrorS(err, "Error deleting userspace chain")
						encounteredError = true
					}
				}
			}
		}
	}
	return encounteredError
}

// shutdown closes all service port proxies and returns from the proxy's
// sync loop. Used from testcases.
func (proxier *Proxier) shutdown() {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()

	for serviceName, info := range proxier.serviceMap {
		proxier.cleanupPortalAndProxy(serviceName, info, true)
	}
	proxier.cleanupStaleStickySessions()
	close(proxier.stopChan)
}

func (proxier *Proxier) isInitialized() bool {
	return atomic.LoadInt32(&proxier.initialized) > 0
}

// Sync is called to synchronize the proxier state to iptables as soon as possible.
func (proxier *Proxier) Sync() {
	proxier.mu.Lock()
	proxier.forceFullSync = true
	proxier.mu.Unlock()
	proxier.syncRunner.Run()
}

func (proxier *Proxier) syncProxyRules() {
	start := time.Now()
	defer func() {
		klog.V(4).InfoS("Userspace syncProxyRules complete", "elapsed", time.Since(start))
	}()

	// don't sync rules till we've received services and endpoints
	if !proxier.isInitialized() {
		klog.V(2).InfoS("Not syncing userspace proxy until Services and Endpoints have been received from master")
		return
	}

	proxier.mu.Lock()
	defer proxier.mu.Unlock()

	now := proxier.now()
	if now.Before(proxier.portalRetry.at) {
		proxier.syncRunner.RetryAfter(proxier.portalRetry.at.Sub(now))
		return
	}
	periodic := !now.Before(proxier.nextFullSync)
	full := periodic || proxier.forceFullSync
	proxier.serviceChangesLock.Lock()
	changed := len(proxier.serviceChanges) != 0
	proxier.serviceChangesLock.Unlock()

	// An earlier Run resets the runner timer. Always re-arm the earliest
	// absolute deadline, including when the queued work was superseded.
	if !full && !changed && proxier.portalRetry.at.IsZero() {
		if next := proxier.nextSync(); now.Before(next) {
			proxier.syncRunner.RetryAfter(next.Sub(now))
			return
		}
	}

	if err := iptablesInit(proxier.iptables); err != nil {
		proxier.retryPortals(err)
		return
	}
	proxier.serviceChangesLock.Lock()
	changes := proxier.serviceChanges
	proxier.serviceChanges = make(map[types.NamespacedName]*serviceChange)
	proxier.serviceChangesLock.Unlock()

	// Release all superseded bindings before any port is reclaimed. Check the
	// resulting rules, including failed removals, before publishing a new route.
	entries := orderedServiceChanges(changes)
	proxier.cleanupOrphanedServices()
	for _, entry := range entries {
		proxier.unmergeService(entry.change.previous, entry.change.current)
	}
	if err := proxier.cleanupOrphanedRules(); err != nil {
		// Keep the previous ports too: a delete during backoff must still
		// release unchanged bindings. Never overwrite a newer event.
		proxier.serviceChangesLock.Lock()
		for name, change := range changes {
			if change.current != nil && proxier.serviceChanges[name] == nil {
				proxier.serviceChanges[name] = change
			}
		}
		proxier.serviceChangesLock.Unlock()
		proxier.retryPortals(err)
		return
	}
	proxier.portalRetry = retryDeadline{}
	if full || len(changes) != 0 {
		proxier.localAddrs = utilproxy.GetLocalAddrSet()
	}
	if periodic {
		proxier.nextFullSync = now.Add(proxier.syncPeriod)
	}
	if full {
		proxier.forceFullSync = false
		proxier.ensurePortals()
		proxier.cleanupStaleStickySessions()
	}
	for _, entry := range entries {
		service := entry.change.current
		proxier.mergeService(service, proxier.currentServicePortNames(service))
	}
	for name, retry := range proxier.serviceRetries {
		if retry.at.After(now) || changes[name.NamespacedName] != nil {
			continue
		}
		service, queued := proxier.desiredService(name.NamespacedName)
		if queued {
			continue // A newer change must unmerge the previous ports first.
		}
		if servicePortByName(service, name.Port) == nil || service.UID != retry.uid || !proxier.serviceIncarnationStillExists(name, retry.uid) {
			delete(proxier.serviceRetries, name)
			continue
		}
		proxier.mergeService(service, sets.NewString(name.Port))
	}
	proxier.syncRunner.RetryAfter(proxier.nextSync().Sub(proxier.now()))
}

func (proxier *Proxier) retryPortals(err error) {
	klog.ErrorS(err, "Failed to reconcile userspace portal rules")
	proxier.backoff(&proxier.portalRetry)
	proxier.syncRunner.RetryAfter(proxier.portalRetry.delay)
}

func (proxier *Proxier) nextSync() time.Time {
	next := proxier.nextFullSync
	for _, retry := range proxier.serviceRetries {
		if retry.at.Before(next) {
			next = retry.at
		}
	}
	for _, info := range proxier.serviceMap {
		if info.teardownPending && info.teardownRetry.at.Before(next) {
			next = info.teardownRetry.at
		}
	}
	return next
}

func (proxier *Proxier) backoff(retry *retryDeadline) {
	if retry.delay == 0 {
		retry.delay = proxier.minSyncPeriod
	} else {
		retry.delay *= 2
	}
	if retry.delay <= 0 || retry.delay > proxier.syncPeriod {
		retry.delay = proxier.syncPeriod
	}
	retry.at = proxier.now().Add(retry.delay)
}

// SyncLoop runs periodic work.  This is expected to run as a goroutine or as the main loop of the app.  It does not return.
func (proxier *Proxier) SyncLoop() {
	proxier.syncRunner.Loop(proxier.stopChan)
}

// Ensure that portals exist for all services.
func (proxier *Proxier) ensurePortals() {
	// NB: This does not remove rules that should not be present.
	for name, info := range proxier.serviceMap {
		if info.teardownPending {
			continue
		}
		err := proxier.openPortal(name, info)
		if err != nil {
			klog.ErrorS(err, "Failed to ensure portal", "servicePortName", name)
		}
	}
}

// clean up any stale sticky session records in the hash map.
func (proxier *Proxier) cleanupStaleStickySessions() {
	for name := range proxier.serviceMap {
		proxier.loadBalancer.CleanupStaleStickySessions(name)
	}
}

func (proxier *Proxier) stopProxy(service proxy.ServicePortName, info *ServiceInfo) error {
	info.setAlive(false)
	if info.nodePort != 0 {
		if err := proxier.releaseNodePort(nil, info.nodePort, info); err != nil {
			return err
		}
	}
	if !info.socketClosed {
		if err := info.socket.Close(); err != nil && !errors.Is(err, net.ErrClosed) && !isClosedError(err) {
			return err
		}
		info.socketClosed = true
	}
	if current, exists := proxier.serviceMap[service]; exists && current == info {
		delete(proxier.serviceMap, service)
	}
	if !info.proxyPortReleased {
		port := info.socket.ListenPort()
		proxier.proxyPorts.Release(port)
		info.proxyPortReleased = true
	}
	return nil
}

func (proxier *Proxier) getServiceInfo(service proxy.ServicePortName) (*ServiceInfo, bool) {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()
	info, ok := proxier.serviceMap[service]
	return info, ok
}

func (proxier *Proxier) SetNamespaceExistsHandler(handler NamespaceExistsFunc) {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()
	proxier.namespaceExists = handler
}

func (proxier *Proxier) SetServiceExistsHandler(handler ServiceExistsFunc) {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()
	proxier.serviceExists = handler
}

// SetServiceUIDExistsHandler validates the exact Service incarnation behind a
// managed portal. A name-only existence check cannot detect a missed delete
// followed by a same-name replacement.
func (proxier *Proxier) SetServiceUIDExistsHandler(handler ServiceUIDExistsFunc) {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()
	proxier.serviceUIDExists = handler
}

// SetManagedServiceHandler identifies the opt-in data path directly from the
// Service event, avoiding cross-handler ordering dependencies.
func (proxier *Proxier) SetManagedServiceHandler(handler ManagedServiceFunc) {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()
	proxier.managedService = handler
}

// SetServicePendingHandler reports a managed Service before its portal is
// opened, allowing consumers to fail closed without depending on informer
// handler ordering.
func (proxier *Proxier) SetServicePendingHandler(handler ServicePendingFunc) {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()
	proxier.servicePending = handler
}

// SetServiceAppliedHandler reports the real portal lifecycle for managed
// Services. applied=true is emitted only after portal and load-balancer setup.
func (proxier *Proxier) SetServiceAppliedHandler(handler ServiceAppliedFunc) {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()
	proxier.serviceApplied = handler
}

// SetServiceRemovedHandler reports that the exact Service incarnation no
// longer owns a portal or proxy socket. A final deletion also removes the
// shared legacy load-balancer state; a same-port replacement preserves its
// endpoint cache so legacy traffic does not wait for another Endpoints event.
func (proxier *Proxier) SetServiceRemovedHandler(handler ServiceRemovedFunc) {
	proxier.mu.Lock()
	defer proxier.mu.Unlock()
	proxier.serviceRemoved = handler
}

// Hold the NodePort for the entire setup. No listener, rules or proxy port
// have to be rolled back when another host process already owns it.
func (proxier *Proxier) startProxy(name proxy.ServicePortName, info *ServiceInfo) error {
	if info.nodePort != 0 {
		if err := proxier.claimNodePort(nil, info.nodePort, name, info); err != nil {
			return err
		}
	}

	port, err := proxier.proxyPorts.AllocateNext()
	if err == nil {
		err = proxier.listen(name, info, port)
		if err == nil {
			return nil
		}
		proxier.proxyPorts.Release(port)
	}
	if info.nodePort != 0 {
		if closeErr := proxier.releaseNodePort(nil, info.nodePort, info); closeErr != nil {
			// Only the NodePort was opened. Keep its owner for teardown without
			// deleting rules or releasing a proxy port that was never installed.
			info.teardownPending, info.portalClosed = true, true
			info.socketClosed, info.proxyPortReleased = true, true
			proxier.serviceMap[name] = info
			proxier.backoff(&info.teardownRetry)
			return fmt.Errorf("%w (releasing NodePort: %v)", err, closeErr)
		}
	}
	return err
}

// Pass port=0 to allocate a random port.
func (proxier *Proxier) listen(name proxy.ServicePortName, info *ServiceInfo, port int) error {
	sock, err := proxier.makeProxySocket(info.protocol, proxier.listenIP, port)
	if err != nil {
		return err
	}
	_, portStr, err := net.SplitHostPort(sock.Addr().String())
	if err != nil {
		sock.Close()
		return err
	}
	info.proxyPort, err = strconv.Atoi(portStr)
	if err != nil {
		sock.Close()
		return err
	}
	info.socket = sock
	info.Timeout = proxier.udpIdleTimeout
	info.ActiveClients = newClientCache()
	info.setAlive(true)
	proxier.serviceMap[name] = info
	klog.V(2).InfoS("Proxying for service", "service", name, "protocol", info.protocol, "portNum", info.proxyPort)
	go func() {
		defer runtime.HandleCrash()
		sock.ProxyLoop(name, info, proxier.loadBalancer)
	}()
	return nil
}

func (proxier *Proxier) cleanupPortalAndProxy(serviceName proxy.ServicePortName, info *ServiceInfo, removeLoadBalancer bool) error {
	proxier.notifyServiceApplied(serviceName, info, false)
	info.teardownPending = true
	info.removeLoadBalancer = info.removeLoadBalancer || removeLoadBalancer
	if !info.portalClosed {
		if err := proxier.closePortal(serviceName, info); err != nil {
			proxier.backoff(&info.teardownRetry)
			return fmt.Errorf("failed to close portal for %q: %w", serviceName, err)
		}
		info.portalClosed = true
	}
	if err := proxier.stopProxy(serviceName, info); err != nil {
		proxier.backoff(&info.teardownRetry)
		return fmt.Errorf("failed to stop service %q: %w", serviceName, err)
	}
	if info.removeLoadBalancer {
		// A final teardown request can outlive the Service incarnation that
		// created it. Re-check the latest desired state at the commit point so
		// a same-name/same-port replacement does not lose an Endpoints update
		// that arrived while teardown was being retried.
		proxier.deleteLoadBalancerServiceIfUndesired(serviceName)
	}
	info.teardownPending = false
	proxier.notifyServiceRemoved(serviceName, info)
	return nil
}

func orderedServiceChanges(changes map[types.NamespacedName]*serviceChange) []serviceChangeEntry {
	entries := make([]serviceChangeEntry, 0, len(changes))
	for name, change := range changes {
		entries = append(entries, serviceChangeEntry{name: name, change: change})
	}

	sort.Slice(entries, func(i, j int) bool {
		leftOrder := serviceChangeOrder(entries[i].change)
		rightOrder := serviceChangeOrder(entries[j].change)
		if leftOrder != rightOrder {
			return leftOrder < rightOrder
		}
		if entries[i].name.Namespace != entries[j].name.Namespace {
			return entries[i].name.Namespace < entries[j].name.Namespace
		}
		return entries[i].name.Name < entries[j].name.Name
	})

	return entries
}

func serviceChangeOrder(change *serviceChange) int {
	switch {
	case change == nil:
		return 3
	case change.previous != nil && change.current == nil:
		return 0
	case change.previous != nil:
		return 1
	default:
		return 2
	}
}

func servicePortNames(service *v1.Service) sets.String {
	if service == nil || utilproxy.ShouldSkipService(service) {
		return nil
	}

	existingPorts := sets.NewString()
	for i := range service.Spec.Ports {
		existingPorts.Insert(service.Spec.Ports[i].Name)
	}
	return existingPorts
}

func (proxier *Proxier) currentServicePortNames(service *v1.Service) sets.String {
	if service == nil || utilproxy.ShouldSkipService(service) {
		return nil
	}

	existingPorts := sets.NewString()
	for i := range service.Spec.Ports {
		servicePort := &service.Spec.Ports[i]
		serviceName := proxy.ServicePortName{
			NamespacedName: types.NamespacedName{Namespace: service.Namespace, Name: service.Name},
			Port:           servicePort.Name,
		}
		exists := proxier.serviceIncarnationStillExists(serviceName, service.UID)
		if exists {
			existingPorts.Insert(servicePort.Name)
		} else {
			klog.InfoS("Skipping stale service port from current state", "servicePortName", serviceName)
		}
	}
	return existingPorts
}

func (proxier *Proxier) serviceStillExists(serviceName proxy.ServicePortName) bool {
	if proxier.namespaceExists != nil && !proxier.namespaceExists(serviceName.NamespacedName.Namespace) {
		return false
	}
	if proxier.serviceExists != nil && !proxier.serviceExists(serviceName) {
		return false
	}
	return true
}

func (proxier *Proxier) serviceIncarnationStillExists(serviceName proxy.ServicePortName, uid types.UID) bool {
	if proxier.serviceUIDExists != nil {
		return proxier.serviceUIDExists(serviceName, uid)
	}
	return proxier.serviceStillExists(serviceName)
}

func (proxier *Proxier) cleanupOrphanedServices() {
	staleUDPServices := sets.NewString()
	for serviceName, info := range proxier.serviceMap {
		if info.teardownPending {
			if !info.teardownRetry.at.IsZero() && proxier.now().Before(info.teardownRetry.at) {
				continue
			}
			removeLoadBalancer := info.removeLoadBalancer || !proxier.desiredServicePortExists(serviceName)
			if err := proxier.cleanupPortalAndProxy(serviceName, info, removeLoadBalancer); err != nil {
				klog.ErrorS(err, "Failed to retry portal and proxy teardown", "servicePortName", serviceName)
				continue
			}
			info.setFinished()
			continue
		}
		exists := proxier.serviceIncarnationStillExists(serviceName, info.serviceUID)
		if exists {
			continue
		}

		klog.InfoS("Cleaning up orphaned service from proxier state", "servicePortName", serviceName)
		if info.protocol == v1.ProtocolUDP {
			staleUDPServices.Insert(info.portal.ip.String())
		}

		if err := proxier.cleanupPortalAndProxy(serviceName, info, true); err != nil {
			klog.ErrorS(err, "Failed to cleanup orphaned service")
			continue
		}
		info.setFinished()
	}

	for _, svcIP := range staleUDPServices.UnsortedList() {
		if err := conntrack.ClearEntriesForIP(proxier.exec, svcIP, v1.ProtocolUDP); err != nil {
			klog.ErrorS(err, "Failed to delete stale orphaned service IP connections", "ip", svcIP)
		}
	}
}

func (proxier *Proxier) mergeService(service *v1.Service, existingPorts sets.String) sets.String {
	if service == nil || utilproxy.ShouldSkipService(service) {
		return nil
	}
	if existingPorts == nil {
		existingPorts = servicePortNames(service)
	}
	svcName := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
	managed := proxier.managedService != nil && proxier.managedService(service)
	for i := range service.Spec.Ports {
		servicePort := &service.Spec.Ports[i]
		if !existingPorts.Has(servicePort.Name) {
			continue
		}
		serviceName := proxy.ServicePortName{NamespacedName: svcName, Port: servicePort.Name}
		retry := proxier.serviceRetries[serviceName]
		if retry.uid != service.UID || retry.port != servicePort.Port ||
			retry.nodePort != servicePort.NodePort || retry.protocol != servicePort.Protocol {
			retry = serviceRetry{
				uid: service.UID, port: servicePort.Port,
				nodePort: servicePort.NodePort, protocol: servicePort.Protocol,
			}
		} else if proxier.now().Before(retry.at) {
			continue
		}
		if old := proxier.serviceMap[serviceName]; old != nil && old.teardownPending {
			// The replacement can start as soon as this teardown completes.
			retry.at = old.teardownRetry.at
			proxier.serviceRetries[serviceName] = retry
			continue
		}
		err := proxier.setupServicePort(serviceName, service, servicePort, managed)
		if err == nil {
			delete(proxier.serviceRetries, serviceName)
			continue
		}
		if errors.Is(err, errPortInUse) {
			retry.delay = 0
			// A busy port waits for maintenance unless we observe its release.
			retry.at = proxier.nextFullSync
		} else {
			proxier.backoff(&retry.retryDeadline)
		}
		proxier.serviceRetries[serviceName] = retry
		klog.ErrorS(err, "Failed to set up service port", "servicePortName", serviceName, "retryAt", retry.at)
	}
	return existingPorts
}

func (proxier *Proxier) setupServicePort(name proxy.ServicePortName, service *v1.Service, port *v1.ServicePort, managed bool) error {
	if old := proxier.serviceMap[name]; old != nil {
		if sameConfig(old, service, port, managed) {
			return nil
		}
		if err := proxier.cleanupPortalAndProxy(name, old, false); err != nil {
			return err
		}
		old.setFinished()
	}

	info := &ServiceInfo{
		portal:              portal{ip: netutils.ParseIPSloppy(service.Spec.ClusterIP), port: int(port.Port)},
		protocol:            port.Protocol,
		nodePort:            int(port.NodePort),
		serviceUID:          service.UID,
		managed:             managed,
		externalIPs:         service.Spec.ExternalIPs,
		loadBalancerStatus:  *service.Status.LoadBalancer.DeepCopy(),
		sessionAffinityType: service.Spec.SessionAffinity,
	}
	if info.sessionAffinityType == v1.ServiceAffinityClientIP {
		info.stickyMaxAgeSeconds = int(*service.Spec.SessionAffinityConfig.ClientIP.TimeoutSeconds)
	}
	if err := proxier.startProxy(name, info); err != nil {
		return err
	}
	proxier.notifyServicePending(name, info)
	err := proxier.openPortal(name, info)
	if err == nil {
		err = proxier.loadBalancer.NewService(name, info.sessionAffinityType, info.stickyMaxAgeSeconds)
	}
	if err == nil && !proxier.bindingStillCurrent(name, info) {
		// The informer can advance during iptables calls. Never acknowledge
		// a port that was removed or replaced while we were installing it.
		return proxier.cleanupPortalAndProxy(name, info, true)
	}
	if err != nil {
		if cleanupErr := proxier.cleanupPortalAndProxy(name, info, false); cleanupErr != nil {
			klog.ErrorS(cleanupErr, "Failed to roll back service port", "servicePortName", name)
		}
		return err
	}
	info.setStarted()
	proxier.notifyServiceApplied(name, info, true)
	return nil
}

func (proxier *Proxier) bindingStillCurrent(name proxy.ServicePortName, info *ServiceInfo) bool {
	if proxier.serviceUIDExists != nil && !proxier.serviceUIDExists(name, info.serviceUID) {
		return false
	}
	// The same UID and port name can acquire a different binding while
	// iptables is running. Check the latest queued change as well.
	current, queued := proxier.desiredService(name.NamespacedName)
	if !queued {
		return true
	}
	port := servicePortByName(current, name.Port)
	return port != nil && sameConfig(info, current, port, proxier.managedService != nil && proxier.managedService(current))
}

func servicePortByName(service *v1.Service, name string) *v1.ServicePort {
	if service == nil || utilproxy.ShouldSkipService(service) {
		return nil
	}
	for i := range service.Spec.Ports {
		if service.Spec.Ports[i].Name == name {
			return &service.Spec.Ports[i]
		}
	}
	return nil
}

func (proxier *Proxier) unmergeService(service, current *v1.Service) {
	if service == nil || utilproxy.ShouldSkipService(service) {
		return
	}
	staleUDPServices := sets.NewString()
	managed := current != nil && proxier.managedService != nil && proxier.managedService(current)
	svcName := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
	for i := range service.Spec.Ports {
		servicePort := &service.Spec.Ports[i]
		serviceName := proxy.ServicePortName{NamespacedName: svcName, Port: servicePort.Name}
		info := proxier.serviceMap[serviceName]
		port := servicePortByName(current, servicePort.Name)
		if port != nil && (info == nil || info.teardownPending || sameConfig(info, current, port, managed)) {
			continue
		}

		if retry, ok := proxier.serviceRetries[serviceName]; ok && retry.uid == service.UID {
			delete(proxier.serviceRetries, serviceName)
		}
		klog.V(1).InfoS("Stopping service", "serviceName", serviceName)
		if info == nil {
			// Setup or replacement teardown may already have removed the proxy
			// socket. Clear independently learned endpoint state only if a newer
			// desired Service has not already reclaimed the same named port.
			proxier.deleteLoadBalancerServiceIfUndesired(serviceName)
			continue
		}

		if info.teardownPending {
			info.removeLoadBalancer = true
			continue
		}
		if port == nil && info.protocol == v1.ProtocolUDP {
			staleUDPServices.Insert(info.portal.ip.String())
		}

		if err := proxier.cleanupPortalAndProxy(serviceName, info, port == nil); err != nil {
			klog.ErrorS(err, "Clean up portal and proxy")
			continue
		}
		info.setFinished()
	}
	for _, svcIP := range staleUDPServices.UnsortedList() {
		if err := conntrack.ClearEntriesForIP(proxier.exec, svcIP, v1.ProtocolUDP); err != nil {
			klog.ErrorS(err, "Failed to delete stale service IP connections", "ip", svcIP)
		}
	}
}

func (proxier *Proxier) serviceChange(previous, current *v1.Service, detail string) {
	var svcName types.NamespacedName
	if current != nil {
		svcName = types.NamespacedName{Namespace: current.Namespace, Name: current.Name}
	} else {
		svcName = types.NamespacedName{Namespace: previous.Namespace, Name: previous.Name}
	}
	klog.V(4).InfoS("Record service change", "action", detail, "svcName", svcName)

	proxier.serviceChangesLock.Lock()
	defer proxier.serviceChangesLock.Unlock()
	if current == nil {
		if desired := proxier.desiredServices[svcName]; desired != nil && desired.UID != previous.UID {
			return // Late tombstone for a replaced Service.
		}
		delete(proxier.desiredServices, svcName)
	} else {
		if previous == nil {
			previous = proxier.desiredServices[svcName]
		}
		if reflect.DeepEqual(previous, current) {
			return // Unchanged relist. Keep any pending work.
		}
		proxier.desiredServices[svcName] = current.DeepCopy()
	}

	change, exists := proxier.serviceChanges[svcName]
	if !exists {
		// change.previous is only set for new changes. We must keep
		// the oldest service info (or nil) because correct unmerging
		// depends on the next update/del after a merge, not subsequent
		// updates.
		change = &serviceChange{previous: previous}
		proxier.serviceChanges[svcName] = change
	}

	// Always use the most current service (or nil) as change.current
	change.current = current

	// Only a never-applied add followed by a delete can disappear. An
	// update that reverts to the old binding may follow a partial teardown.
	if change.previous == nil && change.current == nil {
		delete(proxier.serviceChanges, svcName)
	} else if proxier.isInitialized() {
		// change will have an effect, ask the proxy to sync
		proxier.syncRunner.Run()
	}
}

func (proxier *Proxier) desiredService(name types.NamespacedName) (*v1.Service, bool) {
	proxier.serviceChangesLock.Lock()
	defer proxier.serviceChangesLock.Unlock()
	return proxier.desiredServices[name], proxier.serviceChanges[name] != nil
}

func (proxier *Proxier) desiredServicePortExists(serviceName proxy.ServicePortName) bool {
	proxier.serviceChangesLock.Lock()
	defer proxier.serviceChangesLock.Unlock()
	return proxier.desiredServicePortExistsLocked(serviceName)
}

func (proxier *Proxier) desiredServicePortExistsLocked(serviceName proxy.ServicePortName) bool {
	desired := proxier.desiredServices[serviceName.NamespacedName]
	return servicePortByName(desired, serviceName.Port) != nil
}

// deleteLoadBalancerServiceIfUndesired serializes the final delete with
// Service desired-state updates. Endpoints and Service informers are
// independent, so deleting solely from an old teardown flag could otherwise
// erase endpoint state already published for a replacement Service.
func (proxier *Proxier) deleteLoadBalancerServiceIfUndesired(serviceName proxy.ServicePortName) {
	proxier.serviceChangesLock.Lock()
	defer proxier.serviceChangesLock.Unlock()
	if proxier.desiredServicePortExistsLocked(serviceName) {
		return
	}
	proxier.loadBalancer.DeleteService(serviceName)
}

// OnServiceAdd is called whenever creation of new service object
// is observed.
func (proxier *Proxier) OnServiceAdd(service *v1.Service) {
	proxier.serviceChange(nil, service, "OnServiceAdd")
}

// OnServiceUpdate is called whenever modification of an existing
// service object is observed.
func (proxier *Proxier) OnServiceUpdate(oldService, service *v1.Service) {
	proxier.serviceChange(oldService, service, "OnServiceUpdate")
}

// OnServiceDelete is called whenever deletion of an existing service
// object is observed.
func (proxier *Proxier) OnServiceDelete(service *v1.Service) {
	proxier.serviceChange(service, nil, "OnServiceDelete")
}

// OnServiceSynced is called once all the initial event handlers were
// called and the state is fully propagated to local cache.
func (proxier *Proxier) OnServiceSynced() {
	klog.V(2).InfoS("Userspace OnServiceSynced")

	// Mark services as initialized and (if endpoints are already
	// initialized) the entire proxy as initialized
	atomic.StoreInt32(&proxier.servicesSynced, 1)
	if atomic.LoadInt32(&proxier.endpointsSynced) > 0 && atomic.CompareAndSwapInt32(&proxier.initialized, 0, 1) {
		proxier.syncRunner.Run()
	}
}

// OnEndpointsAdd is called whenever creation of new endpoints object
// is observed.
func (proxier *Proxier) OnEndpointsAdd(endpoints *v1.Endpoints) {
	proxier.loadBalancer.OnEndpointsAdd(endpoints)
}

// OnEndpointsUpdate is called whenever modification of an existing
// endpoints object is observed.
func (proxier *Proxier) OnEndpointsUpdate(oldEndpoints, endpoints *v1.Endpoints) {
	proxier.loadBalancer.OnEndpointsUpdate(oldEndpoints, endpoints)
}

// OnEndpointsDelete is called whenever deletion of an existing endpoints
// object is observed.
func (proxier *Proxier) OnEndpointsDelete(endpoints *v1.Endpoints) {
	proxier.loadBalancer.OnEndpointsDelete(endpoints)
}

// OnEndpointsSynced is called once all the initial event handlers were
// called and the state is fully propagated to local cache.
func (proxier *Proxier) OnEndpointsSynced() {
	klog.V(2).InfoS("Userspace OnEndpointsSynced")
	proxier.loadBalancer.OnEndpointsSynced()

	// Mark endpoints as initialized and (if services are already
	// initialized) the entire proxy as initialized
	atomic.StoreInt32(&proxier.endpointsSynced, 1)
	if atomic.LoadInt32(&proxier.servicesSynced) > 0 && atomic.CompareAndSwapInt32(&proxier.initialized, 0, 1) {
		proxier.syncRunner.Run()
	}
}

func sameConfig(info *ServiceInfo, service *v1.Service, port *v1.ServicePort, managed bool) bool {
	if info.teardownPending || info.serviceUID != service.UID || info.managed != managed {
		return false
	}
	if info.protocol != port.Protocol || info.portal.port != int(port.Port) || info.nodePort != int(port.NodePort) {
		return false
	}
	if !info.portal.ip.Equal(netutils.ParseIPSloppy(service.Spec.ClusterIP)) {
		return false
	}
	if !ipsEqual(info.externalIPs, service.Spec.ExternalIPs) {
		return false
	}
	if !servicehelper.LoadBalancerStatusEqual(&info.loadBalancerStatus, &service.Status.LoadBalancer) {
		return false
	}
	if info.sessionAffinityType != service.Spec.SessionAffinity {
		return false
	}
	return true
}

func (proxier *Proxier) notifyServicePending(service proxy.ServicePortName, info *ServiceInfo) {
	if info == nil || !info.managed || proxier.servicePending == nil {
		return
	}
	proxier.servicePending(service, info.serviceUID)
}

func (proxier *Proxier) notifyServiceApplied(service proxy.ServicePortName, info *ServiceInfo, applied bool) {
	if info == nil || !info.managed || proxier.serviceApplied == nil {
		return
	}
	proxier.serviceApplied(service, info.serviceUID, applied)
}

func (proxier *Proxier) notifyServiceRemoved(service proxy.ServicePortName, info *ServiceInfo) {
	if info == nil || !info.managed || proxier.serviceRemoved == nil {
		return
	}
	proxier.serviceRemoved(service, info.serviceUID)
}

func ipsEqual(lhs, rhs []string) bool {
	if len(lhs) != len(rhs) {
		return false
	}
	for i := range lhs {
		if lhs[i] != rhs[i] {
			return false
		}
	}
	return true
}

func (proxier *Proxier) openPortal(service proxy.ServicePortName, info *ServiceInfo) error {
	err := proxier.openOnePortal(info.portal, service, info)
	if err != nil {
		return err
	}
	for _, publicIP := range info.externalIPs {
		err = proxier.openOnePortal(portal{netutils.ParseIPSloppy(publicIP), info.portal.port, true}, service, info)
		if err != nil {
			return err
		}
	}
	for _, ingress := range info.loadBalancerStatus.Ingress {
		if ingress.IP != "" {
			err = proxier.openOnePortal(portal{netutils.ParseIPSloppy(ingress.IP), info.portal.port, false}, service, info)
			if err != nil {
				return err
			}
		}
	}
	if info.nodePort != 0 {
		err = proxier.openNodePort(info.nodePort, info.protocol, proxier.listenIP, info.proxyPort, service)
		if err != nil {
			return err
		}
	}
	return nil
}

func (proxier *Proxier) openOnePortal(portal portal, name proxy.ServicePortName, info *ServiceInfo) error {
	protocol, proxyIP, proxyPort := info.protocol, proxier.listenIP, info.proxyPort
	if proxier.localAddrs.Has(portal.ip) {
		err := proxier.claimNodePort(portal.ip, portal.port, name, info)
		if err != nil {
			return err
		}
	}

	// Handle traffic from containers.
	args := proxier.iptablesContainerPortalArgs(portal.ip, portal.isExternal, false, portal.port, protocol, proxyIP, proxyPort, name)
	portalAddress := net.JoinHostPort(portal.ip.String(), strconv.Itoa(portal.port))
	existed, err := proxier.iptables.EnsureRule(iptables.Append, iptables.TableNAT, iptablesContainerPortalChain, args...)
	if err != nil {
		klog.ErrorS(err, "Failed to install iptables rule for service", "chain", iptablesContainerPortalChain, "servicePortName", name, "args", args)
		return err
	}
	if !existed {
		klog.V(3).InfoS("Opened iptables from-containers portal for service", "servicePortName", name, "protocol", protocol, "portalAddress", portalAddress)
	}
	if portal.isExternal {
		args := proxier.iptablesContainerPortalArgs(portal.ip, false, true, portal.port, protocol, proxyIP, proxyPort, name)
		existed, err := proxier.iptables.EnsureRule(iptables.Append, iptables.TableNAT, iptablesContainerPortalChain, args...)
		if err != nil {
			klog.ErrorS(err, "Failed to install iptables rule that opens service for local traffic", "chain", iptablesContainerPortalChain, "servicePortName", name, "args", args)
			return err
		}
		if !existed {
			klog.V(3).InfoS("Opened iptables from-containers portal for service for local traffic", "servicePortName", name, "protocol", protocol, "portalAddress", portalAddress)
		}

		args = proxier.iptablesHostPortalArgs(portal.ip, true, portal.port, protocol, proxyIP, proxyPort, name)
		existed, err = proxier.iptables.EnsureRule(iptables.Append, iptables.TableNAT, iptablesHostPortalChain, args...)
		if err != nil {
			klog.ErrorS(err, "Failed to install iptables rule for service for dst-local traffic", "chain", iptablesHostPortalChain, "servicePortName", name)
			return err
		}
		if !existed {
			klog.V(3).InfoS("Opened iptables from-host portal for service for dst-local traffic", "servicePortName", name, "protocol", protocol, "portalAddress", portalAddress)
		}
		return nil
	}

	// Handle traffic from the host.
	args = proxier.iptablesHostPortalArgs(portal.ip, false, portal.port, protocol, proxyIP, proxyPort, name)
	existed, err = proxier.iptables.EnsureRule(iptables.Append, iptables.TableNAT, iptablesHostPortalChain, args...)
	if err != nil {
		klog.ErrorS(err, "Failed to install iptables rule for service", "chain", iptablesHostPortalChain, "servicePortName", name)
		return err
	}
	if !existed {
		klog.V(3).InfoS("Opened iptables from-host portal for service", "servicePortName", name, "protocol", protocol, "portalAddress", portalAddress)
	}
	return nil
}

// Marks a port as being owned by a particular service, or returns error if already claimed.
// Idempotent: reclaiming with the same owner is not an error
func (proxier *Proxier) claimNodePort(ip net.IP, port int, owner proxy.ServicePortName, info *ServiceInfo) error {
	proxier.portMapMutex.Lock()
	defer proxier.portMapMutex.Unlock()

	key := portMapKey{ip: ip.String(), port: port, protocol: info.protocol}
	existing, found := proxier.portMap[key]
	if !found {
		// Hold the actual port open, even though we use iptables to redirect
		// it.  This ensures that a) it's safe to take and b) that stays true.
		// NOTE: We should not need to have a real listen()ing socket - bind()
		// should be enough, but I can't figure out a way to e2e test without
		// it.  Tools like 'ss' and 'netstat' do not show sockets that are
		// bind()ed but not listen()ed, and at least the default debian netcat
		// has no way to avoid about 10 seconds of retries.
		socket, err := proxier.makeProxySocket(info.protocol, ip, port)
		if err != nil {
			if errors.Is(err, syscall.EADDRINUSE) {
				return fmt.Errorf("%s: %w", key.String(), errPortInUse)
			}
			return fmt.Errorf("can't open node port for %s: %w", key.String(), err)
		}
		proxier.portMap[key] = &portMapValue{owner: owner, info: info, socket: socket}
		klog.V(2).InfoS("Claimed local port", "port", key.String())
		return nil
	}
	if existing.info == info {
		// We are idempotent
		return nil
	}
	return fmt.Errorf("port %s held by %s: %w", key.String(), existing.owner, errPortInUse)
}

// The exact proxy instance owns the socket, even across same-name replacements.
func (proxier *Proxier) releaseNodePort(ip net.IP, port int, info *ServiceInfo) error {
	proxier.portMapMutex.Lock()
	defer proxier.portMapMutex.Unlock()

	key := portMapKey{ip: ip.String(), port: port, protocol: info.protocol}
	if existing := proxier.portMap[key]; existing != nil && existing.info == info {
		if err := existing.socket.Close(); err != nil && !errors.Is(err, net.ErrClosed) && !isClosedError(err) {
			return err
		}
		delete(proxier.portMap, key)
		if ip == nil {
			// Unlike an external bind conflict, a local release is observable.
			// Retry matching waiters after the new bindings in this batch.
			for name, retry := range proxier.serviceRetries {
				if retry.delay == 0 && int(retry.nodePort) == port && retry.protocol == info.protocol {
					retry.at = time.Time{}
					proxier.serviceRetries[name] = retry
				}
			}
		}
	}
	return nil
}

func (proxier *Proxier) openNodePort(nodePort int, protocol v1.Protocol, proxyIP net.IP, proxyPort int, name proxy.ServicePortName) error {
	// Handle traffic from containers.
	args := proxier.iptablesContainerPortalArgs(nil, false, false, nodePort, protocol, proxyIP, proxyPort, name)
	existed, err := proxier.iptables.EnsureRule(iptables.Append, iptables.TableNAT, iptablesContainerNodePortChain, args...)
	if err != nil {
		klog.ErrorS(err, "Failed to install iptables rule for service", "chain", iptablesContainerNodePortChain, "servicePortName", name)
		return err
	}
	if !existed {
		klog.InfoS("Opened iptables from-containers public port for service", "servicePortName", name, "protocol", protocol, "nodePort", nodePort)
	}

	// Handle traffic from the host.
	args = proxier.iptablesHostNodePortArgs(nodePort, protocol, proxyIP, proxyPort, name)
	existed, err = proxier.iptables.EnsureRule(iptables.Append, iptables.TableNAT, iptablesHostNodePortChain, args...)
	if err != nil {
		klog.ErrorS(err, "Failed to install iptables rule for service", "chain", iptablesHostNodePortChain, "servicePortName", name)
		return err
	}
	if !existed {
		klog.InfoS("Opened iptables from-host public port for service", "servicePortName", name, "protocol", protocol, "nodePort", nodePort)
	}

	args = proxier.iptablesNonLocalNodePortArgs(nodePort, protocol, proxyIP, proxyPort, name)
	existed, err = proxier.iptables.EnsureRule(iptables.Append, iptables.TableFilter, iptablesNonLocalNodePortChain, args...)
	if err != nil {
		klog.ErrorS(err, "Failed to install iptables rule for service", "chain", iptablesNonLocalNodePortChain, "servicePortName", name)
		return err
	}
	if !existed {
		klog.InfoS("Opened iptables from-non-local public port for service", "servicePortName", name, "protocol", protocol, "nodePort", nodePort)
	}

	return nil
}

func (proxier *Proxier) closePortal(service proxy.ServicePortName, info *ServiceInfo) error {
	// Collect errors and report them all at the end.
	el := proxier.closeOnePortal(info.portal, service, info)
	for _, publicIP := range info.externalIPs {
		el = append(el, proxier.closeOnePortal(portal{netutils.ParseIPSloppy(publicIP), info.portal.port, true}, service, info)...)
	}
	for _, ingress := range info.loadBalancerStatus.Ingress {
		if ingress.IP != "" {
			el = append(el, proxier.closeOnePortal(portal{netutils.ParseIPSloppy(ingress.IP), info.portal.port, false}, service, info)...)
		}
	}
	if info.nodePort != 0 {
		el = append(el, proxier.closeNodePort(info.nodePort, info.protocol, proxier.listenIP, info.proxyPort, service)...)
	}
	if len(el) == 0 {
		klog.V(3).InfoS("Closed iptables portals for service", "servicePortName", service)
	} else {
		klog.ErrorS(nil, "Some errors closing iptables portals for service", "servicePortName", service)
	}
	return utilerrors.NewAggregate(el)
}

func (proxier *Proxier) closeOnePortal(portal portal, name proxy.ServicePortName, info *ServiceInfo) []error {
	protocol, proxyIP, proxyPort := info.protocol, proxier.listenIP, info.proxyPort
	el := []error{}
	if err := proxier.releaseNodePort(portal.ip, portal.port, info); err != nil {
		el = append(el, err)
	}

	// Handle traffic from containers.
	args := proxier.iptablesContainerPortalArgs(portal.ip, portal.isExternal, false, portal.port, protocol, proxyIP, proxyPort, name)
	if err := proxier.iptables.DeleteRule(iptables.TableNAT, iptablesContainerPortalChain, args...); err != nil {
		klog.ErrorS(err, "Failed to delete iptables rule for service", "chain", iptablesContainerPortalChain, "servicePortName", name)
		el = append(el, err)
	}

	if portal.isExternal {
		args := proxier.iptablesContainerPortalArgs(portal.ip, false, true, portal.port, protocol, proxyIP, proxyPort, name)
		if err := proxier.iptables.DeleteRule(iptables.TableNAT, iptablesContainerPortalChain, args...); err != nil {
			klog.ErrorS(err, "Failed to delete iptables rule for service", "chain", iptablesContainerPortalChain, "servicePortName", name)
			el = append(el, err)
		}

		args = proxier.iptablesHostPortalArgs(portal.ip, true, portal.port, protocol, proxyIP, proxyPort, name)
		if err := proxier.iptables.DeleteRule(iptables.TableNAT, iptablesHostPortalChain, args...); err != nil {
			klog.ErrorS(err, "Failed to delete iptables rule for service", "chain", iptablesHostPortalChain, "servicePortName", name)
			el = append(el, err)
		}
		return el
	}

	// Handle traffic from the host (portalIP is not external).
	args = proxier.iptablesHostPortalArgs(portal.ip, false, portal.port, protocol, proxyIP, proxyPort, name)
	if err := proxier.iptables.DeleteRule(iptables.TableNAT, iptablesHostPortalChain, args...); err != nil {
		klog.ErrorS(err, "Failed to delete iptables rule for service", "chain", iptablesHostPortalChain, "servicePortName", name)
		el = append(el, err)
	}

	return el
}

func (proxier *Proxier) closeNodePort(nodePort int, protocol v1.Protocol, proxyIP net.IP, proxyPort int, name proxy.ServicePortName) []error {
	el := []error{}

	// Handle traffic from containers.
	args := proxier.iptablesContainerPortalArgs(nil, false, false, nodePort, protocol, proxyIP, proxyPort, name)
	if err := proxier.iptables.DeleteRule(iptables.TableNAT, iptablesContainerNodePortChain, args...); err != nil {
		klog.ErrorS(err, "Failed to delete iptables rule for service", "chain", iptablesContainerNodePortChain, "servicePortName", name)
		el = append(el, err)
	}

	// Handle traffic from the host.
	args = proxier.iptablesHostNodePortArgs(nodePort, protocol, proxyIP, proxyPort, name)
	if err := proxier.iptables.DeleteRule(iptables.TableNAT, iptablesHostNodePortChain, args...); err != nil {
		klog.ErrorS(err, "Failed to delete iptables rule for service", "chain", iptablesHostNodePortChain, "servicePortName", name)
		el = append(el, err)
	}

	// Handle traffic not local to the host
	args = proxier.iptablesNonLocalNodePortArgs(nodePort, protocol, proxyIP, proxyPort, name)
	if err := proxier.iptables.DeleteRule(iptables.TableFilter, iptablesNonLocalNodePortChain, args...); err != nil {
		klog.ErrorS(err, "Failed to delete iptables rule for service", "chain", iptablesNonLocalNodePortChain, "servicePortName", name)
		el = append(el, err)
	}

	return el
}

// See comments in the *PortalArgs() functions for some details about why we
// use two chains for portals.
var iptablesContainerPortalChain iptables.Chain = "KUBE-PORTALS-CONTAINER"
var iptablesHostPortalChain iptables.Chain = "KUBE-PORTALS-HOST"

// Chains for NodePort services
var iptablesContainerNodePortChain iptables.Chain = "KUBE-NODEPORT-CONTAINER"
var iptablesHostNodePortChain iptables.Chain = "KUBE-NODEPORT-HOST"
var iptablesNonLocalNodePortChain iptables.Chain = "KUBE-NODEPORT-NON-LOCAL"

// Ensure that the iptables infrastructure we use is set up.  This can safely be called periodically.
func iptablesInit(ipt iptables.Interface) error {
	// TODO: There is almost certainly room for optimization here.  E.g. If
	// we knew the service-cluster-ip-range CIDR we could fast-track outbound packets not
	// destined for a service. There's probably more, help wanted.

	// Danger - order of these rules matters here:
	//
	// We match portal rules first, then NodePort rules.  For NodePort rules, we filter primarily on --dst-type LOCAL,
	// because we want to listen on all local addresses, but don't match internet traffic with the same dst port number.
	//
	// There is one complication (per thockin):
	// -m addrtype --dst-type LOCAL is what we want except that it is broken (by intent without foresight to our usecase)
	// on at least GCE. Specifically, GCE machines have a daemon which learns what external IPs are forwarded to that
	// machine, and configure a local route for that IP, making a match for --dst-type LOCAL when we don't want it to.
	// Removing the route gives correct behavior until the daemon recreates it.
	// Killing the daemon is an option, but means that any non-kubernetes use of the machine with external IP will be broken.
	//
	// This applies to IPs on GCE that are actually from a load-balancer; they will be categorized as LOCAL.
	// _If_ the chains were in the wrong order, and the LB traffic had dst-port == a NodePort on some other service,
	// the NodePort would take priority (incorrectly).
	// This is unlikely (and would only affect outgoing traffic from the cluster to the load balancer, which seems
	// doubly-unlikely), but we need to be careful to keep the rules in the right order.
	args := []string{ /* service-cluster-ip-range matching could go here */ }
	args = append(args, "-m", "comment", "--comment", "handle ClusterIPs; NOTE: this must be before the NodePort rules")
	if _, err := ipt.EnsureChain(iptables.TableNAT, iptablesContainerPortalChain); err != nil {
		return err
	}
	if _, err := ipt.EnsureRule(iptables.Prepend, iptables.TableNAT, iptables.ChainPrerouting, append(args, "-j", string(iptablesContainerPortalChain))...); err != nil {
		return err
	}
	if _, err := ipt.EnsureChain(iptables.TableNAT, iptablesHostPortalChain); err != nil {
		return err
	}
	if _, err := ipt.EnsureRule(iptables.Prepend, iptables.TableNAT, iptables.ChainOutput, append(args, "-j", string(iptablesHostPortalChain))...); err != nil {
		return err
	}

	// This set of rules matches broadly (addrtype & destination port), and therefore must come after the portal rules
	args = []string{"-m", "addrtype", "--dst-type", "LOCAL"}
	args = append(args, "-m", "comment", "--comment", "handle service NodePorts; NOTE: this must be the last rule in the chain")
	if _, err := ipt.EnsureChain(iptables.TableNAT, iptablesContainerNodePortChain); err != nil {
		return err
	}
	if _, err := ipt.EnsureRule(iptables.Append, iptables.TableNAT, iptables.ChainPrerouting, append(args, "-j", string(iptablesContainerNodePortChain))...); err != nil {
		return err
	}
	if _, err := ipt.EnsureChain(iptables.TableNAT, iptablesHostNodePortChain); err != nil {
		return err
	}
	if _, err := ipt.EnsureRule(iptables.Append, iptables.TableNAT, iptables.ChainOutput, append(args, "-j", string(iptablesHostNodePortChain))...); err != nil {
		return err
	}

	// Create a chain intended to explicitly allow non-local NodePort
	// traffic to work around default-deny iptables configurations
	// that would otherwise reject such traffic.
	args = []string{"-m", "comment", "--comment", "Ensure that non-local NodePort traffic can flow"}
	if _, err := ipt.EnsureChain(iptables.TableFilter, iptablesNonLocalNodePortChain); err != nil {
		return err
	}
	if _, err := ipt.EnsureRule(iptables.Prepend, iptables.TableFilter, iptables.ChainInput, append(args, "-j", string(iptablesNonLocalNodePortChain))...); err != nil {
		return err
	}

	// TODO: Verify order of rules.
	return nil
}

// Flush all of our custom iptables rules.
func iptablesFlush(ipt iptables.Interface) error {
	el := []error{}
	if err := ipt.FlushChain(iptables.TableNAT, iptablesContainerPortalChain); err != nil {
		el = append(el, err)
	}
	if err := ipt.FlushChain(iptables.TableNAT, iptablesHostPortalChain); err != nil {
		el = append(el, err)
	}
	if err := ipt.FlushChain(iptables.TableNAT, iptablesContainerNodePortChain); err != nil {
		el = append(el, err)
	}
	if err := ipt.FlushChain(iptables.TableNAT, iptablesHostNodePortChain); err != nil {
		el = append(el, err)
	}
	if err := ipt.FlushChain(iptables.TableFilter, iptablesNonLocalNodePortChain); err != nil {
		el = append(el, err)
	}
	if len(el) != 0 {
		klog.ErrorS(utilerrors.NewAggregate(el), "Some errors flushing old iptables portals")
	}
	return utilerrors.NewAggregate(el)
}

// Used below.
var zeroIPv4 = netutils.ParseIPSloppy("0.0.0.0")
var localhostIPv4 = netutils.ParseIPSloppy("127.0.0.1")

var zeroIPv6 = netutils.ParseIPSloppy("::")
var localhostIPv6 = netutils.ParseIPSloppy("::1")

// Build a slice of iptables args that are common to from-container and from-host portal rules.
func iptablesCommonPortalArgs(destIP net.IP, addPhysicalInterfaceMatch bool, addDstLocalMatch bool, destPort int, protocol v1.Protocol, service proxy.ServicePortName) []string {
	// This list needs to include all fields as they are eventually spit out
	// by iptables-save.  This is because some systems do not support the
	// 'iptables -C' arg, and so fall back on parsing iptables-save output.
	// If this does not match, it will not pass the check.  For example:
	// adding the /32 on the destination IP arg is not strictly required,
	// but causes this list to not match the final iptables-save output.
	// This is fragile and I hope one day we can stop supporting such old
	// iptables versions.
	args := []string{
		"-m", "comment",
		"--comment", service.String(),
		"-p", strings.ToLower(string(protocol)),
		"-m", strings.ToLower(string(protocol)),
		"--dport", fmt.Sprintf("%d", destPort),
	}

	if destIP != nil {
		args = append(args, "-d", destIP.String())
	}

	if addPhysicalInterfaceMatch {
		args = append(args, "-m", "physdev", "!", "--physdev-is-in")
	}

	if addDstLocalMatch {
		args = append(args, "-m", "addrtype", "--dst-type", "LOCAL")
	}

	return args
}

// Build a slice of iptables args for a from-container portal rule.
func (proxier *Proxier) iptablesContainerPortalArgs(destIP net.IP, addPhysicalInterfaceMatch bool, addDstLocalMatch bool, destPort int, protocol v1.Protocol, proxyIP net.IP, proxyPort int, service proxy.ServicePortName) []string {
	args := iptablesCommonPortalArgs(destIP, addPhysicalInterfaceMatch, addDstLocalMatch, destPort, protocol, service)

	// This is tricky.
	//
	// If the proxy is bound (see Proxier.listenIP) to 0.0.0.0 ("any
	// interface") we want to use REDIRECT, which sends traffic to the
	// "primary address of the incoming interface" which means the container
	// bridge, if there is one.  When the response comes, it comes from that
	// same interface, so the NAT matches and the response packet is
	// correct.  This matters for UDP, since there is no per-connection port
	// number.
	//
	// The alternative would be to use DNAT, except that it doesn't work
	// (empirically):
	//   * DNAT to 127.0.0.1 = Packets just disappear - this seems to be a
	//     well-known limitation of iptables.
	//   * DNAT to eth0's IP = Response packets come from the bridge, which
	//     breaks the NAT, and makes things like DNS not accept them.  If
	//     this could be resolved, it would simplify all of this code.
	//
	// If the proxy is bound to a specific IP, then we have to use DNAT to
	// that IP.  Unlike the previous case, this works because the proxy is
	// ONLY listening on that IP, not the bridge.
	//
	// Why would anyone bind to an address that is not inclusive of
	// localhost?  Apparently some cloud environments have their public IP
	// exposed as a real network interface AND do not have firewalling.  We
	// don't want to expose everything out to the world.
	//
	// Unfortunately, I don't know of any way to listen on some (N > 1)
	// interfaces but not ALL interfaces, short of doing it manually, and
	// this is simpler than that.
	//
	// If the proxy is bound to localhost only, all of this is broken.  Not
	// allowed.
	if proxyIP.Equal(zeroIPv4) || proxyIP.Equal(zeroIPv6) {
		// TODO: Can we REDIRECT with IPv6?
		args = append(args, "-j", "REDIRECT", "--to-ports", fmt.Sprintf("%d", proxyPort))
	} else {
		// TODO: Can we DNAT with IPv6?
		args = append(args, "-j", "DNAT", "--to-destination", net.JoinHostPort(proxyIP.String(), strconv.Itoa(proxyPort)))
	}
	return args
}

// Build a slice of iptables args for a from-host portal rule.
func (proxier *Proxier) iptablesHostPortalArgs(destIP net.IP, addDstLocalMatch bool, destPort int, protocol v1.Protocol, proxyIP net.IP, proxyPort int, service proxy.ServicePortName) []string {
	args := iptablesCommonPortalArgs(destIP, false, addDstLocalMatch, destPort, protocol, service)

	// This is tricky.
	//
	// If the proxy is bound (see Proxier.listenIP) to 0.0.0.0 ("any
	// interface") we want to do the same as from-container traffic and use
	// REDIRECT.  Except that it doesn't work (empirically).  REDIRECT on
	// local packets sends the traffic to localhost (special case, but it is
	// documented) but the response comes from the eth0 IP (not sure why,
	// truthfully), which makes DNS unhappy.
	//
	// So we have to use DNAT.  DNAT to 127.0.0.1 can't work for the same
	// reason.
	//
	// So we do our best to find an interface that is not a loopback and
	// DNAT to that.  This works (again, empirically).
	//
	// If the proxy is bound to a specific IP, then we have to use DNAT to
	// that IP.  Unlike the previous case, this works because the proxy is
	// ONLY listening on that IP, not the bridge.
	//
	// If the proxy is bound to localhost only, this should work, but we
	// don't allow it for now.
	if proxyIP.Equal(zeroIPv4) || proxyIP.Equal(zeroIPv6) {
		proxyIP = proxier.hostIP
	}
	// TODO: Can we DNAT with IPv6?
	args = append(args, "-j", "DNAT", "--to-destination", net.JoinHostPort(proxyIP.String(), strconv.Itoa(proxyPort)))
	return args
}

// Build a slice of iptables args for a from-host public-port rule.
// See iptablesHostPortalArgs
// TODO: Should we just reuse iptablesHostPortalArgs?
func (proxier *Proxier) iptablesHostNodePortArgs(nodePort int, protocol v1.Protocol, proxyIP net.IP, proxyPort int, service proxy.ServicePortName) []string {
	args := iptablesCommonPortalArgs(nil, false, false, nodePort, protocol, service)

	if proxyIP.Equal(zeroIPv4) || proxyIP.Equal(zeroIPv6) {
		proxyIP = proxier.hostIP
	}
	// TODO: Can we DNAT with IPv6?
	args = append(args, "-j", "DNAT", "--to-destination", net.JoinHostPort(proxyIP.String(), strconv.Itoa(proxyPort)))
	return args
}

// Build a slice of iptables args for an from-non-local public-port rule.
func (proxier *Proxier) iptablesNonLocalNodePortArgs(nodePort int, protocol v1.Protocol, proxyIP net.IP, proxyPort int, service proxy.ServicePortName) []string {
	args := iptablesCommonPortalArgs(nil, false, false, proxyPort, protocol, service)
	args = append(args, "-m", "state", "--state", "NEW", "-j", "ACCEPT")
	return args
}

func isTooManyFDsError(err error) bool {
	return strings.Contains(err.Error(), "too many open files")
}

func isClosedError(err error) bool {
	// A brief discussion about handling closed error here:
	// https://code.google.com/p/go/issues/detail?id=4373#c14
	// TODO: maybe create a stoppable TCP listener that returns a StoppedError
	return strings.HasSuffix(err.Error(), "use of closed network connection")
}
