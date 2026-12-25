package userspace

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kubernetes/pkg/proxy"
	"k8s.io/kubernetes/pkg/util/iptables"
)

func serviceKey(s *v1.Service) proxy.ServicePortName {
	return proxy.ServicePortName{NamespacedName: types.NamespacedName{Namespace: s.Namespace, Name: s.Name}, Port: s.Spec.Ports[0].Name}
}

// Advance time explicitly to exercise repeated wakeups and informer resyncs
// without waiting for real retry intervals.
func newRetryProxier(t *testing.T, ipt iptables.Interface, socket ProxySocketFunc) (*Proxier, *managedRetryRunner, func(time.Duration)) {
	t.Helper()
	ip := net.ParseIP("169.254.20.10")
	p, err := createProxier(&fakeLoadBalancer{}, ip, ipt, nil, ip, nil, 30*time.Second, time.Second, time.Second, socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.shutdown)
	runner := &managedRetryRunner{}
	p.syncRunner = runner
	now := time.Unix(0, 0)
	p.now = func() time.Time { return now }
	atomic.StoreInt32(&p.initialized, 1)
	return p, runner, func(d time.Duration) { now = now.Add(d) }
}

type countingIPTables struct {
	*fakeIPTables
	saves, checks, deletes int
}

func (ipt *countingIPTables) SaveInto(table iptables.Table, buf *bytes.Buffer) error {
	ipt.saves++
	return ipt.fakeIPTables.SaveInto(table, buf)
}

func (ipt *countingIPTables) EnsureRule(pos iptables.RulePosition, table iptables.Table, chain iptables.Chain, args ...string) (bool, error) {
	ipt.checks++
	return ipt.fakeIPTables.EnsureRule(pos, table, chain, args...)
}

func (ipt *countingIPTables) DeleteRule(table iptables.Table, chain iptables.Chain, args ...string) error {
	ipt.deletes++
	return ipt.fakeIPTables.DeleteRule(table, chain, args...)
}

func TestNodePortConflictDoesNotAmplifyPeriodicWork(t *testing.T) {
	ipt := &countingIPTables{fakeIPTables: newFakeIPTables()}
	busy := true
	binds, proxies := 0, 0
	p, runner, advance := newRetryProxier(t, ipt, func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
		if ip == nil {
			binds++
			if busy {
				return nil, &net.OpError{Op: "listen", Err: fmt.Errorf("bind: %w", syscall.EADDRINUSE)}
			}
		} else {
			proxies++
		}
		return newFakeProxySocket(proto, ip, port)
	})
	svc := testService("sample", "multi", "busy", "10.96.0.12", 80, 30001)
	svc.UID = "multi"
	svc.Spec.Ports = append(svc.Spec.Ports, v1.ServicePort{Name: "other", Protocol: v1.ProtocolTCP, Port: 81})
	name := serviceKey(svc)
	other := name
	other.Port = "other"
	p.OnServiceAdd(svc)
	p.syncProxyRules()
	healthy := p.serviceMap[other]
	if healthy == nil || !healthy.IsStarted() || p.serviceMap[name] != nil || len(p.portMap) != 0 || binds != 1 || proxies != 1 || ipt.deletes != 0 {
		t.Fatalf("partial start or rollback on busy port: binds=%d proxies=%d deletes=%d", binds, proxies, ipt.deletes)
	}
	if runner.runs != 1 || runner.after != p.syncPeriod || len(p.serviceChanges) != 0 || len(p.serviceRetries) != 1 {
		t.Fatalf("conflict triggered extra work: runner=%+v retries=%v", runner, p.serviceRetries)
	}

	initialChecks := ipt.checks
	for second := 1; second <= 900; second++ {
		advance(time.Second)
		if second == 900 {
			p.OnServiceUpdate(svc, svc.DeepCopy())
		}
		p.syncProxyRules()
		if binds != 1+second/30 || ipt.saves != 2*(1+second/30) || ipt.checks != initialChecks+(5+2)*(second/30) {
			t.Fatalf("second %d: binds=%d saves=%d checks=%d", second, binds, ipt.saves, ipt.checks)
		}
	}
	if proxies != 1 || ipt.deletes != 0 || runner.runs != 1 || len(p.serviceRetries) != 1 || p.serviceMap[other] != healthy {
		t.Fatal("unresolved conflict disturbed a sibling, triggered Run or was lost on informer resync")
	}
	busy = false
	advance(p.syncPeriod)
	p.syncProxyRules()
	if binds != 32 || proxies != 2 || p.serviceMap[name] == nil || p.serviceMap[other] != healthy || len(p.serviceRetries) != 0 || len(p.portMap) != 1 {
		t.Fatal("port did not recover exactly once after resync")
	}
}

func TestPortRetryBackoffAndIndependentServiceUpdates(t *testing.T) {
	ipt := &countingIPTables{fakeIPTables: newFakeIPTables()}
	attempts := 0
	p, runner, advance := newRetryProxier(t, ipt, func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
		if port == 30001 {
			attempts++
			return nil, errors.New("temporary bind failure")
		}
		return newFakeProxySocket(proto, ip, port)
	})
	bad := testService("sample", "bad", "http", "10.96.0.11", 80, 30001)
	good := testService("sample", "good", "http", "10.96.0.12", 80, 30002)
	p.OnServiceAdd(good)
	p.OnServiceAdd(bad)
	p.syncProxyRules()
	healthy := p.serviceMap[serviceKey(good)]
	if healthy == nil || runner.after != time.Second {
		t.Fatal("unrelated Service not running or missing first retry")
	}

	advance(500 * time.Millisecond)
	other := testService("other", "new", "http", "10.96.0.13", 80, 30003)
	p.OnServiceAdd(other)
	before := ipt.checks
	p.syncProxyRules()
	if runner.after != 500*time.Millisecond || attempts != 1 || ipt.checks-before != 5+5 || p.serviceMap[serviceKey(other)] == nil {
		t.Fatalf("unrelated event moved retry or rechecked healthy rules: after=%v attempts=%d checks=%d", runner.after, attempts, ipt.checks-before)
	}
	p.OnServiceDelete(other)
	p.syncProxyRules()
	if p.serviceMap[serviceKey(other)] != nil || attempts != 1 {
		t.Fatal("unrelated delete blocked or caused an early retry")
	}
	advance(500 * time.Millisecond)
	delays := []int{2, 4, 8, 16, 30, 30}
	for i, delay := range delays {
		p.syncProxyRules()
		retry := p.serviceRetries[serviceKey(bad)]
		if attempts != i+2 || retry.delay != time.Duration(delay)*time.Second || p.serviceMap[serviceKey(good)] != healthy {
			t.Fatalf("retry %d: attempts=%d delay=%v", i, attempts, retry.delay)
		}
		if i+1 < len(delays) {
			advance(retry.delay)
		}
	}

	// A real binding change must not wait for the outstanding 30s retry.
	changed := bad.DeepCopy()
	changed.Spec.Ports[0].NodePort = 30004
	p.OnServiceUpdate(bad, changed)
	p.syncProxyRules()
	if len(p.serviceRetries) != 0 || p.serviceMap[serviceKey(bad)] == nil || attempts != 7 {
		t.Fatal("new binding did not replace the failed port")
	}
}

func TestRealNodePortConflictKeepsTCPForwarding(t *testing.T) {
	// Keep actual sockets on loopback. Only iptables is simulated.
	ip := net.IPv4(127, 0, 0, 1)
	backend, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	occupied, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	port := occupied.Addr().(*net.TCPAddr).Port
	p, _, advance := newRetryProxier(t, newFakeIPTables(), func(proto v1.Protocol, _ net.IP, port int) (ProxySocket, error) {
		return newProxySocket(proto, ip, port)
	})
	p.loadBalancer = NewLoadBalancerRR()
	blocked := testService("sample", "blocked", "http", "10.96.0.11", 80, int32(port))
	healthy := testService("sample", "healthy", "http", "10.96.0.12", 80, 0)
	for _, svc := range []*v1.Service{blocked, healthy} {
		p.OnServiceAdd(svc)
		p.OnEndpointsAdd(&v1.Endpoints{ObjectMeta: svc.ObjectMeta, Subsets: []v1.EndpointSubset{{
			Addresses: []v1.EndpointAddress{{IP: ip.String()}},
			Ports:     []v1.EndpointPort{{Name: "http", Port: int32(backend.Addr().(*net.TCPAddr).Port)}},
		}}})
	}
	p.syncProxyRules()
	if p.serviceMap[serviceKey(blocked)] != nil || len(p.portMap) != 0 {
		t.Fatal("occupied port was accepted")
	}

	connect := func(svc *v1.Service) {
		t.Helper()
		info := p.serviceMap[serviceKey(svc)]
		if info == nil {
			t.Fatalf("%s was not installed", svc.Name)
		}
		client, err := net.DialTimeout("tcp", info.socket.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		deadline := time.Now().Add(2 * time.Second)
		backend.SetDeadline(deadline)
		upstream, err := backend.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		defer upstream.Close()
		client.SetDeadline(deadline)
		upstream.SetDeadline(deadline)
		if _, err := client.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		if _, err := upstream.Read(b[:]); err != nil || b[0] != 'x' {
			t.Fatalf("forwarding failed: %q, %v", b, err)
		}
	}
	connect(healthy)
	occupied.Close()
	advance(p.syncPeriod)
	p.syncProxyRules()
	connect(blocked)
	connect(healthy)
	p.OnServiceDelete(blocked)
	p.syncProxyRules()
	reclaimed, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip, Port: port})
	if err != nil {
		t.Fatalf("NodePort was not released: %v", err)
	}
	reclaimed.Close()
}

func TestNodePortReplacementAndInternalConflict(t *testing.T) {
	p, _, advance := newRetryProxier(t, newFakeIPTables(), newFakeProxySocket)
	old := testService("sample", "first", "http", "10.96.0.10", 80, 30001)
	old.UID = "old"
	p.OnServiceAdd(old)
	p.syncProxyRules()
	key := portMapKey{ip: net.IP(nil).String(), port: 30001, protocol: v1.ProtocolTCP}
	oldInfo := p.serviceMap[serviceKey(old)]
	oldSocket := p.portMap[key].socket.(*fakeProxySocket)
	other := testService("sample", "second", "http", "10.96.0.11", 80, 30001)
	other.UID = "second"
	p.OnServiceAdd(other)
	p.syncProxyRules()
	if p.serviceMap[serviceKey(other)] != nil || oldSocket.closed.Load() || p.portMap[key].info != oldInfo {
		t.Fatal("a conflicting Service displaced the active owner")
	}
	replacement := old.DeepCopy()
	replacement.UID = "new"
	p.OnServiceUpdate(old, replacement)
	p.syncProxyRules()
	claim := p.portMap[key]
	if !oldSocket.closed.Load() || claim.info == oldInfo || claim.info.serviceUID != "new" {
		t.Fatal("replacement did not acquire its own claim")
	}
	p.releaseNodePort(nil, key.port, oldInfo)
	p.OnServiceDelete(old)
	p.syncProxyRules()
	if p.portMap[key] != claim || claim.socket.(*fakeProxySocket).closed.Load() {
		t.Fatal("old UID closed the new incarnation's socket")
	}
	p.OnServiceDelete(replacement)
	p.syncProxyRules()
	if len(p.serviceRetries) != 0 || p.portMap[key] == nil || p.portMap[key].owner != serviceKey(other) {
		t.Fatal("waiting Service missed the release of a locally owned NodePort")
	}
	advance(p.syncPeriod)
	p.syncProxyRules()
	if p.portMap[key].owner != serviceKey(other) || len(p.serviceRetries) != 0 {
		t.Fatal("waiting Service did not recover after internal owner left")
	}
}

func TestPortRetryProtectsReusedClusterIP(t *testing.T) {
	ipt := &reconcileIPTables{fakeIPTables: newFakeIPTables()}
	busy := true
	p, _, advance := newRetryProxier(t, ipt, func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
		if ip == nil && busy {
			return nil, syscall.EADDRINUSE
		}
		return newFakeProxySocket(proto, ip, port)
	})
	service := testService("sample", "replacement", "http", "10.96.0.12", 80, 30001)
	service.UID = "current"
	p.OnServiceAdd(service)
	p.syncProxyRules()
	oldName := serviceKey(service)
	oldName.Name = "deleted"
	old := p.iptablesContainerPortalArgs(net.ParseIP(service.Spec.ClusterIP), false, false, 80, v1.ProtocolTCP, p.listenIP, 40000, oldName)
	ipt.EnsureRule(iptables.Append, iptables.TableNAT, iptablesContainerPortalChain, old...)
	ipt.failure = "delete"
	busy = false
	advance(p.syncPeriod)
	p.syncProxyRules()
	if len(p.portMap) != 0 || len(p.serviceMap) != 0 || len(p.serviceRetries) != 1 {
		t.Fatal("failed cleanup lost a retry or published a shadowed route")
	}
	ipt.failure = ""
	advance(p.minSyncPeriod)
	p.syncProxyRules()
	if _, shadow := ipt.rules[iptables.TableNAT][iptablesContainerPortalChain][ruleKey(old)]; shadow || len(p.serviceMap) != 1 || len(p.serviceRetries) != 0 {
		t.Fatal("recovery did not replace the stale target")
	}
}

type failNodeRuleIPTables struct {
	*fakeIPTables
	fail bool
}

func (ipt *failNodeRuleIPTables) EnsureRule(pos iptables.RulePosition, table iptables.Table, chain iptables.Chain, args ...string) (bool, error) {
	if ipt.fail && chain == iptablesHostNodePortChain {
		return false, errors.New("host NodePort rule failed")
	}
	return ipt.fakeIPTables.EnsureRule(pos, table, chain, args...)
}

func TestClaimRollbackAndRetry(t *testing.T) {
	for _, failure := range []string{"allocate", "listen", "portal"} {
		t.Run(failure, func(t *testing.T) {
			ipt := &failNodeRuleIPTables{fakeIPTables: newFakeIPTables(), fail: failure == "portal"}
			var claims []*fakeProxySocket
			listenFailure := failure == "listen"
			p, runner, advance := newRetryProxier(t, ipt, func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
				if ip != nil && listenFailure {
					return nil, syscall.EADDRINUSE // internal proxy port, not the NodePort
				}
				sock, err := newFakeProxySocket(proto, ip, port)
				if ip == nil {
					claims = append(claims, sock.(*fakeProxySocket))
				}
				return sock, err
			})
			if failure == "allocate" {
				p.proxyPorts = &failingManagedPortAllocator{}
			}
			svc := testService("sample", "frontend", "http", "10.96.0.12", 80, 30001)
			p.OnServiceAdd(svc)
			p.syncProxyRules()
			if len(claims) != 1 || !claims[0].closed.Load() || len(p.portMap) != 0 || len(p.serviceMap) != 0 || runner.after != time.Second {
				t.Fatalf("setup failure left a claim, proxy or incorrect delay: claims=%d retry=%v", len(claims), runner.after)
			}
			for _, chain := range []iptables.Chain{iptablesContainerPortalChain, iptablesHostPortalChain, iptablesContainerNodePortChain, iptablesHostNodePortChain} {
				if len(ipt.rules[iptables.TableNAT][chain]) != 0 {
					t.Fatalf("partial rules left in %s", chain)
				}
			}
			p.proxyPorts = &randomAllocator{}
			ipt.fail, listenFailure = false, false
			advance(runner.after)
			p.syncProxyRules()
			if len(claims) != 2 || claims[1].closed.Load() || len(p.serviceMap) != 1 || len(p.serviceRetries) != 0 {
				t.Fatal("failed setup did not recover")
			}
		})
	}
}

func TestServiceReplacementDuringRetryNeverAcknowledgesOldUID(t *testing.T) {
	p, _, advance := newRetryProxier(t, newFakeIPTables(), newFakeProxySocket)
	old := testService("sample", "runtime", "tcp", "10.96.0.12", 80, 0)
	old.UID = "old"
	replacement := old.DeepCopy()
	replacement.UID = "new"
	current := old
	p.SetManagedServiceHandler(func(*v1.Service) bool { return true })
	p.SetServiceUIDExistsHandler(func(_ proxy.ServicePortName, uid types.UID) bool { return current.UID == uid })
	var applied []types.UID
	p.SetServiceAppliedHandler(func(_ proxy.ServicePortName, uid types.UID, ready bool) {
		if ready {
			applied = append(applied, uid)
		}
	})
	p.proxyPorts = &failingManagedPortAllocator{}
	p.OnServiceAdd(old)
	p.syncProxyRules()
	p.proxyPorts = &randomAllocator{}
	p.SetServicePendingHandler(func(_ proxy.ServicePortName, uid types.UID) {
		if uid == old.UID {
			current = replacement
			p.OnServiceUpdate(old, replacement)
		}
	})
	advance(time.Second)
	p.syncProxyRules()
	if len(applied) != 0 || len(p.serviceMap) != 0 {
		t.Fatal("old UID was published after replacement")
	}
	p.syncProxyRules()
	if len(applied) != 1 || applied[0] != replacement.UID || len(p.serviceRetries) != 0 {
		t.Fatalf("wrong final activation: %v", applied)
	}
}

func TestPeriodicMaintenanceSurvivesFrequentChanges(t *testing.T) {
	ipt := newFakeIPTables()
	p, runner, advance := newRetryProxier(t, ipt, newFakeProxySocket)
	healthy := testService("sample", "healthy", "http", "10.96.0.12", 80, 0)
	p.OnServiceAdd(healthy)
	p.syncProxyRules()
	host := ipt.rules[iptables.TableNAT][iptablesHostPortalChain]
	if len(host) != 1 {
		t.Fatal("missing initial portal")
	}
	for key := range host {
		delete(host, key)
	}
	for i := 1; i <= 30; i++ {
		advance(time.Second)
		update := healthy.DeepCopy()
		update.ResourceVersion = fmt.Sprint(i)
		p.OnServiceUpdate(healthy, update)
		p.syncProxyRules()
		healthy = update
		if i < 30 && (len(host) != 0 || runner.after != time.Duration(30-i)*time.Second) {
			t.Fatalf("unrelated update moved maintenance at %ds: wait %v", i, runner.after)
		}
	}
	if len(host) != 1 {
		t.Fatal("periodic repair starved by updates")
	}
	for key := range host {
		delete(host, key)
	}
	p.Sync()
	p.syncProxyRules()
	if len(host) != 1 {
		t.Fatal("explicit Sync did not repair a missing portal")
	}
}

func TestBoundedRunnerRetriesAfterBothCachesSync(t *testing.T) {
	// Exercise the real runner, without polling syncProxyRules from the test.
	ip := net.ParseIP("169.254.20.10")
	attempts := 0
	p, err := createProxier(&fakeLoadBalancer{}, ip, newFakeIPTables(), nil, ip, nil,
		30*time.Second, 10*time.Millisecond, time.Second,
		func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("temporary listener failure")
			}
			return newFakeProxySocket(proto, ip, port)
		})
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan types.UID, 1)
	p.SetManagedServiceHandler(func(*v1.Service) bool { return true })
	p.SetServiceAppliedHandler(func(_ proxy.ServicePortName, uid types.UID, ok bool) {
		if ok {
			ready <- uid
		}
	})
	svc := testService("sample", "runtime", "http", "10.96.0.12", 80, 0)
	svc.UID = "current"
	p.OnServiceAdd(svc)
	p.OnServiceSynced()
	p.syncProxyRules()
	if attempts != 0 {
		t.Fatal("started before endpoints were synced")
	}
	done := make(chan struct{})
	go func() { defer close(done); p.SyncLoop() }()
	defer func() { p.shutdown(); <-done }()
	p.OnEndpointsSynced()
	select {
	case uid := <-ready:
		if uid != svc.UID || attempts != 2 {
			t.Fatalf("uid=%s attempts=%d", uid, attempts)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("automatic retry required an unrelated event or full sync")
	}
}

func TestSwapNodePortsReleasesBothOldOwnersBeforeSetup(t *testing.T) {
	p, _, _ := newRetryProxier(t, newFakeIPTables(), newFakeProxySocket)
	svc := testService("sample", "pair", "a", "10.96.0.20", 80, 30001)
	svc.Spec.Ports = append(svc.Spec.Ports, v1.ServicePort{Name: "b", Port: 81, NodePort: 30002, Protocol: v1.ProtocolTCP})
	p.OnServiceAdd(svc)
	p.syncProxyRules()
	swap := svc.DeepCopy()
	swap.Spec.Ports[0].NodePort, swap.Spec.Ports[1].NodePort = 30002, 30001
	p.OnServiceUpdate(svc, swap)
	p.syncProxyRules()
	if len(p.serviceRetries) != 0 || len(p.portMap) != 2 {
		t.Fatalf("old claims blocked swap for a maintenance period: %v", p.serviceRetries)
	}
	for key, v := range p.portMap {
		if key.port == 30002 && v.owner.Port != "a" || key.port == 30001 && v.owner.Port != "b" {
			t.Fatalf("stale owner %v on %d", v.owner, key.port)
		}
	}
}

func TestDeleteFailureBlocksReusedClusterIPInSameBatch(t *testing.T) {
	ipt := &reconcileIPTables{fakeIPTables: newFakeIPTables()}
	p, _, advance := newRetryProxier(t, ipt, newFakeProxySocket)
	old := testService("sample", "old", "http", "10.96.0.10", 80, 0)
	next := testService("sample", "next", "http", old.Spec.ClusterIP, 80, 0)
	old.UID, next.UID = "old", "next"
	p.SetManagedServiceHandler(func(*v1.Service) bool { return true })
	applied := 0
	p.SetServiceAppliedHandler(func(_ proxy.ServicePortName, uid types.UID, ready bool) {
		if ready && uid == next.UID {
			applied++
		}
	})
	p.OnServiceAdd(old)
	p.syncProxyRules()
	ipt.failure = "delete"
	p.OnServiceDelete(old)
	p.OnServiceAdd(next)
	p.syncProxyRules()
	if applied != 0 || p.serviceMap[serviceKey(next)] != nil {
		t.Fatal("new ClusterIP acknowledged before the old target was removed")
	}
	ipt.failure = ""
	advance(time.Second)
	p.syncProxyRules()
	if applied != 1 || len(p.serviceMap) != 1 || len(ipt.rules[iptables.TableNAT][iptablesContainerPortalChain]) != 1 {
		t.Fatal("new ClusterIP did not recover cleanly")
	}
}

func TestTeardownDeadlineUnaffectedByServiceChanges(t *testing.T) {
	sock := &stagedCloseProxySocket{closeErrors: []error{errors.New("close"), errors.New("close")}}
	p, runner, advance := newRetryProxier(t, newFakeIPTables(), func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
		if sock.closeCalls == 0 {
			return sock, nil
		}
		return newFakeProxySocket(proto, ip, port)
	})
	old := testService("sample", "old", "http", "10.96.0.10", 80, 0)
	p.OnServiceAdd(old)
	p.syncProxyRules()
	p.OnServiceDelete(old)
	p.syncProxyRules()
	advance(500 * time.Millisecond)
	healthy := testService("sample", "other", "http", "10.96.0.11", 80, 0)
	p.OnServiceAdd(healthy)
	p.syncProxyRules()
	if sock.closeCalls != 1 || runner.after != 500*time.Millisecond || p.serviceMap[serviceKey(healthy)] == nil {
		t.Fatalf("unrelated addition advanced or delayed teardown: calls=%d wait=%v", sock.closeCalls, runner.after)
	}
	advance(500 * time.Millisecond)
	p.syncProxyRules()
	if sock.closeCalls != 2 || runner.after != 2*time.Second {
		t.Fatalf("second attempt: calls=%d wait=%v", sock.closeCalls, runner.after)
	}
	advance(2 * time.Second)
	p.syncProxyRules()
	if sock.closeCalls != 3 || len(p.serviceMap) != 1 || p.serviceMap[serviceKey(healthy)] == nil {
		t.Fatal("teardown did not complete independently")
	}
}

func TestPortChangedDuringSetupDoesNotAcknowledgeStaleBinding(t *testing.T) {
	p, _, _ := newRetryProxier(t, newFakeIPTables(), newFakeProxySocket)
	old := testService("sample", "svc", "http", "10.96.0.20", 80, 30001)
	old.UID = "same"
	next := old.DeepCopy()
	next.Spec.Ports[0].NodePort = 30002
	p.SetManagedServiceHandler(func(*v1.Service) bool { return true })
	p.SetServiceUIDExistsHandler(func(_ proxy.ServicePortName, uid types.UID) bool { return uid == old.UID })
	var applied []int
	p.SetServiceAppliedHandler(func(k proxy.ServicePortName, _ types.UID, ready bool) {
		if ready {
			applied = append(applied, p.serviceMap[k].nodePort)
		}
	})
	p.SetServicePendingHandler(func(k proxy.ServicePortName, _ types.UID) {
		if p.serviceMap[k].nodePort == 30001 {
			p.OnServiceUpdate(old, next)
		}
	})
	p.OnServiceAdd(old)
	p.syncProxyRules()
	p.syncProxyRules()
	if len(applied) != 1 || applied[0] != 30002 || len(p.portMap) != 1 {
		t.Fatalf("wrong bindings acknowledged: %v", applied)
	}
}

func TestFailedRuleScanThenDeletionStillReleasesUnchangedPort(t *testing.T) {
	ipt := &reconcileIPTables{fakeIPTables: newFakeIPTables()}
	p, runner, advance := newRetryProxier(t, ipt, newFakeProxySocket)
	svc := testService("sample", "svc", "http", "10.96.0.10", 80, 30001)
	p.OnServiceAdd(svc)
	p.syncProxyRules()
	update := svc.DeepCopy()
	update.ResourceVersion = "2"
	ipt.failure = "save"
	p.OnServiceUpdate(svc, update)
	p.syncProxyRules()
	ipt.failure = ""
	p.OnServiceDelete(update)
	advance(500 * time.Millisecond)
	p.syncProxyRules()
	if len(p.portMap) != 1 || runner.after != 500*time.Millisecond {
		t.Fatalf("event bypassed rule scan backoff: wait=%v", runner.after)
	}
	advance(500 * time.Millisecond)
	p.syncProxyRules()
	if len(p.portMap) != 0 || len(p.serviceMap) != 0 || len(p.serviceChanges) != 0 {
		t.Fatal("delete collapsed after an interrupted update, leaving a live claim")
	}
}

func TestFailedNodePortCloseRetainsOwnerUntilRetry(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			sock := &stagedCloseProxySocket{closeErrors: []error{errors.New("close"), net.ErrClosed}}
			p, runner, advance := newRetryProxier(t, newFakeIPTables(), func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
				if ip == nil && sock.closeCalls == 0 {
					return sock, nil
				}
				return newFakeProxySocket(proto, ip, port)
			})
			svc := testService("sample", "svc", "http", "10.96.0.10", 80, 30001)
			if rollback {
				p.proxyPorts = &failingManagedPortAllocator{}
			}
			p.OnServiceAdd(svc)
			p.syncProxyRules()
			if rollback {
				p.proxyPorts = &randomAllocator{}
			} else {
				p.OnServiceDelete(svc)
				p.syncProxyRules()
			}
			if len(p.portMap) != 1 || sock.closeCalls != 1 || runner.after != time.Second {
				t.Fatalf("lost claim on failed close: claims=%d calls=%d retry=%v", len(p.portMap), sock.closeCalls, runner.after)
			}
			advance(time.Second)
			p.syncProxyRules()
			if sock.closeCalls != 2 || len(p.serviceRetries) != 0 || (p.serviceMap[serviceKey(svc)] != nil) != rollback || len(p.portMap) != len(p.serviceMap) {
				t.Fatalf("failed close did not recover: calls=%d claims=%d", sock.closeCalls, len(p.portMap))
			}
		})
	}
}

func TestExplicitSyncKeepsBusyPortOnMaintenance(t *testing.T) {
	attempts := 0
	ipt := &countingIPTables{fakeIPTables: newFakeIPTables()}
	p, runner, advance := newRetryProxier(t, ipt, func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
		if port == 30001 {
			attempts++
			return nil, syscall.EADDRINUSE
		}
		return newFakeProxySocket(proto, ip, port)
	})
	p.OnServiceAdd(testService("sample", "busy", "http", "10.96.0.10", 80, 30001))
	p.syncProxyRules()
	advance(10 * time.Second)
	p.Sync()
	p.syncProxyRules()
	advance(20 * time.Second)
	p.syncProxyRules()
	if attempts != 2 || runner.after != p.syncPeriod || ipt.saves != 6 {
		t.Fatalf("busy port no longer aligned to maintenance: attempts=%d wait=%v saves=%d", attempts, runner.after, ipt.saves)
	}
}

func TestRuleFailureDoesNotLoseRevertedBinding(t *testing.T) {
	ipt := &reconcileIPTables{fakeIPTables: newFakeIPTables()}
	p, _, advance := newRetryProxier(t, ipt, newFakeProxySocket)
	first := testService("sample", "svc", "http", "10.96.0.11", 80, 30001)
	second := first.DeepCopy()
	second.Spec.Ports[0].NodePort = 30002
	p.OnServiceAdd(first)
	p.syncProxyRules()
	ipt.failure = "filter"
	p.OnServiceUpdate(first, second)
	p.syncProxyRules()
	ipt.failure = ""
	p.OnServiceUpdate(second, first)
	advance(time.Second)
	p.syncProxyRules()
	if info := p.serviceMap[serviceKey(first)]; info == nil || info.nodePort != 30001 || len(p.portMap) != 1 {
		t.Fatal("reverted change lost the binding removed before the failed rule check")
	}
}

func TestSameNameRecreationWhileOldSocketIsClosing(t *testing.T) {
	sock := &stagedCloseProxySocket{closeErrors: []error{errors.New("close")}}
	p, _, advance := newRetryProxier(t, newFakeIPTables(), func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
		if ip == nil && sock.closeCalls == 0 {
			return sock, nil
		}
		return newFakeProxySocket(proto, ip, port)
	})
	old := testService("sample", "svc", "http", "10.96.0.10", 80, 30001)
	old.UID = "first"
	next := old.DeepCopy()
	next.UID = "second"
	p.OnServiceAdd(old)
	p.syncProxyRules()
	p.OnServiceDelete(old)
	p.syncProxyRules()
	advance(500 * time.Millisecond)
	p.OnServiceAdd(next)
	p.OnServiceDelete(old)
	p.syncProxyRules()
	advance(500 * time.Millisecond)
	p.syncProxyRules()
	if info := p.serviceMap[serviceKey(next)]; info == nil || info.serviceUID != next.UID || sock.closeCalls != 2 || len(p.serviceRetries) != 0 {
		t.Fatal("new UID missed the successful close and had to wait for an extra retry")
	}
}

func TestNodePortReuseWakesOnlyMatchingProtocol(t *testing.T) {
	udpAttempts := 0
	p, _, advance := newRetryProxier(t, newFakeIPTables(), func(proto v1.Protocol, ip net.IP, port int) (ProxySocket, error) {
		if proto == v1.ProtocolUDP && ip == nil {
			udpAttempts++
			return nil, syscall.EADDRINUSE
		}
		return newFakeProxySocket(proto, ip, port)
	})
	tcp := testService("sample", "tcp", "http", "10.96.0.10", 80, 30001)
	udp := testService("sample", "udp", "dns", "10.96.0.11", 53, 30001)
	udp.Spec.Ports[0].Protocol = v1.ProtocolUDP
	udp.UID = "old"
	p.OnServiceAdd(tcp)
	p.OnServiceAdd(udp)
	p.syncProxyRules()
	p.OnServiceDelete(tcp)
	p.syncProxyRules()
	if udpAttempts != 1 || len(p.serviceRetries) != 1 {
		t.Fatal("TCP release retried an unrelated UDP conflict")
	}
	next := udp.DeepCopy()
	next.UID = "new"
	next.Spec.Ports[0].Protocol = v1.ProtocolTCP
	p.OnServiceDelete(udp)
	p.OnServiceAdd(next)
	p.OnServiceDelete(udp)
	p.syncProxyRules()
	if info := p.serviceMap[serviceKey(next)]; info == nil || info.serviceUID != next.UID || len(p.serviceRetries) != 0 {
		t.Fatal("replacement inherited the old UDP conflict")
	}
	advance(p.syncPeriod)
	p.syncProxyRules()
	if udpAttempts != 1 || len(p.portMap) != 1 {
		t.Fatal("stale UDP retry survived replacement")
	}
}
