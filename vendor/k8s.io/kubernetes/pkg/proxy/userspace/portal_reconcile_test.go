package userspace

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/kubernetes/pkg/proxy"
	"k8s.io/kubernetes/pkg/util/iptables"
)

func TestKernelReconcileRemovesOrphansAndKeepsActivePortals(t *testing.T) {
	ipt := newFakeIPTables()
	p := &Proxier{
		iptables: ipt, listenIP: net.ParseIP("169.254.96.16"), serviceMap: map[proxy.ServicePortName]*ServiceInfo{},
		portMap: map[portMapKey]*portMapValue{}, makeProxySocket: newFakeProxySocket,
	}
	name := proxy.ServicePortName{NamespacedName: types.NamespacedName{Namespace: "active", Name: "redis"}, Port: "tcp"}
	info := &ServiceInfo{portal: portal{ip: net.ParseIP("10.96.0.12"), port: 6379}, protocol: v1.ProtocolTCP, proxyPort: 40000, nodePort: 30000}
	p.serviceMap[name] = info
	active := p.iptablesContainerPortalArgs(info.portal.ip, false, false, 6379, info.protocol, p.listenIP, info.proxyPort, name)
	if err := p.openPortal(name, info); err != nil {
		t.Fatal(err)
	}
	old := append([]string(nil), active...)
	old[len(old)-1] = "169.254.96.16:39999"
	ipt.EnsureRule(iptables.Append, iptables.TableNAT, iptablesContainerPortalChain, old...)
	staleName := name
	staleName.Namespace = "deleted"
	orphan := p.iptablesHostNodePortArgs(30000, info.protocol, p.listenIP, 39998, staleName)
	ipt.EnsureRule(iptables.Append, iptables.TableNAT, iptablesHostNodePortChain, orphan...)
	filter := p.iptablesNonLocalNodePortArgs(30000, info.protocol, p.listenIP, 39998, staleName)
	ipt.EnsureRule(iptables.Append, iptables.TableFilter, iptablesNonLocalNodePortChain, filter...)
	ipt.EnsureRule(iptables.Append, iptables.TableNAT, "OTHER-OWNER", orphan...)
	if err := p.cleanupOrphanedRules(); err != nil {
		t.Fatal(err)
	}
	portals := ipt.rules[iptables.TableNAT][iptablesContainerPortalChain]
	if _, ok := portals[ruleKey(active)]; !ok || len(portals) != 1 {
		t.Fatal("active portal deleted or stale same-name portal retained")
	}
	if _, ok := ipt.rules[iptables.TableNAT][iptablesHostNodePortChain][ruleKey(orphan)]; ok {
		t.Fatal("stale NodePort remains")
	}
	if _, ok := ipt.rules[iptables.TableFilter][iptablesNonLocalNodePortChain][ruleKey(filter)]; ok {
		t.Fatal("orphan filter rule remains")
	}
	// Keep each active rule across repeated syncs, then reclaim all five chains on teardown.
	for _, pending := range []bool{false, true} {
		info.teardownPending = pending
		if err := p.cleanupOrphanedRules(); err != nil {
			t.Fatal(err)
		}
		for table, chains := range ipt.rules {
			for chain, rules := range chains {
				want := 1
				if pending && chain != "OTHER-OWNER" {
					want = 0
				}
				if len(rules) != want {
					t.Fatalf("%s/%s pending=%v: got %d rules, want %d", table, chain, pending, len(rules), want)
				}
			}
		}
	}
}

func TestPortalRuleIdentitySurvivesIPTablesSaveFormatting(t *testing.T) {
	expected := strings.Fields("-m comment --comment ns/svc:tcp -p tcp -m tcp --dport 80 -d 10.96.0.4 -m physdev ! --physdev-is-in -j DNAT --to-destination 169.254.96.16:40000")
	actual := strings.Fields("-d 10.96.0.4/32 -p tcp -m comment --comment ns/svc:tcp -m tcp --dport 80 -m physdev ! --physdev-is-in -j DNAT --to-destination 169.254.96.16:40000")
	if portalRuleKey(expected) != portalRuleKey(actual) {
		t.Fatal("save formatting changed identity")
	}
	actual[len(actual)-1] = "169.254.96.16:40001"
	if portalRuleKey(expected) == portalRuleKey(actual) {
		t.Fatal("different proxy socket considered active")
	}
}

type reconcileIPTables struct {
	*fakeIPTables
	failure  string
	natRules string
}

func (ipt *reconcileIPTables) SaveInto(table iptables.Table, buffer *bytes.Buffer) error {
	if ipt.failure == "save" || (ipt.failure == "filter" && table == iptables.TableFilter) {
		return errors.New("injected iptables-save failure")
	}
	if table == iptables.TableNAT {
		if ipt.natRules != "" {
			buffer.WriteString(ipt.natRules)
			return nil
		}
		if ipt.failure == "parse" {
			buffer.WriteString(`-A KUBE-PORTALS-HOST -m comment --comment "unterminated` + "\n")
		}
	}
	return ipt.fakeIPTables.SaveInto(table, buffer)
}

func (ipt *reconcileIPTables) EnsureChain(table iptables.Table, chain iptables.Chain) (bool, error) {
	if ipt.failure == "init" {
		return false, errors.New("injected chain initialization failure")
	}
	return ipt.fakeIPTables.EnsureChain(table, chain)
}

func (ipt *reconcileIPTables) DeleteRule(table iptables.Table, chain iptables.Chain, args ...string) error {
	if ipt.failure == "delete" {
		return errors.New("injected rule deletion failure")
	}
	return ipt.fakeIPTables.DeleteRule(table, chain, args...)
}

func TestOrphanCleanupFailureDoesNotAcknowledgeShadowedNewRoute(t *testing.T) {
	for _, failure := range []string{"init", "save", "parse", "delete", "filter"} {
		t.Run(failure, func(t *testing.T) {
			ipt := &reconcileIPTables{fakeIPTables: newFakeIPTables()}
			p, err := createProxier(&fakeLoadBalancer{}, net.ParseIP("169.254.20.10"), ipt, nil,
				net.ParseIP("169.254.20.10"), newPortAllocator(utilnet.PortRange{}),
				time.Second, time.Second, time.Second, newFakeProxySocket)
			if err != nil {
				t.Fatal(err)
			}
			defer p.shutdown()
			service := testService("sample", "redis", "tcp", "10.96.0.12", 6379, 0)
			service.UID = "new"
			// A different Service previously owned the same ClusterIP and port.
			oldName := proxy.ServicePortName{NamespacedName: types.NamespacedName{Namespace: "old", Name: "cache"}, Port: "tcp"}
			old := p.iptablesContainerPortalArgs(net.ParseIP(service.Spec.ClusterIP), false, false, 6379, v1.ProtocolTCP, p.listenIP, 39999, oldName)
			ipt.EnsureRule(iptables.Append, iptables.TableNAT, iptablesContainerPortalChain, old...)
			ipt.failure = failure
			applied := false
			p.SetManagedServiceHandler(func(*v1.Service) bool { return true })
			p.SetServiceAppliedHandler(func(_ proxy.ServicePortName, uid types.UID, ready bool) {
				if _, stale := ipt.rules[iptables.TableNAT][iptablesContainerPortalChain][ruleKey(old)]; ready && (uid != service.UID || stale) {
					t.Errorf("acknowledged UID %q with stale ClusterIP rule=%v", uid, stale)
				}
				applied = ready
			})
			p.OnServiceAdd(service)
			atomic.StoreInt32(&p.initialized, 1)
			p.syncProxyRules()
			if _, stale := ipt.rules[iptables.TableNAT][iptablesContainerPortalChain][ruleKey(old)]; failure == "filter" && stale {
				t.Fatal("expected partial cleanup before the filter table failed")
			}
			if applied || len(p.serviceMap) != 0 || len(p.serviceChanges) != 1 {
				t.Fatal("unreconciled old rule allowed a new route to be acknowledged or its update was lost")
			}
			ipt.failure = ""
			p.syncProxyRules()
			if !applied || len(p.serviceMap) != 1 || len(p.serviceChanges) != 0 {
				t.Fatal("route did not recover through the original pending update")
			}
			if _, exists := ipt.rules[iptables.TableNAT][iptablesContainerPortalChain][ruleKey(old)]; exists {
				t.Fatal("old rule still shadows the new route")
			}
		})
	}
}

func TestReconcileSkipsUnownedRulesBeforeParsing(t *testing.T) {
	// A prefix, a jump target and a chain owned in another table must all be ignored.
	ipt := &reconcileIPTables{fakeIPTables: newFakeIPTables(), natRules: `*nat
-A KUBE-PORTALS-HOST-OLD --comment "unterminated
-A OTHER -j KUBE-PORTALS-HOST --comment "unterminated
-A KUBE-NODEPORT-NON-LOCAL --comment "unterminated
-A "KUBE-PORTALS-HOST-OLD" --comment "unterminated
-A  "KUBE-PORTALS-HOST" -m comment --comment "old service" ! -s 10.0.0.1/32 -j DROP
-A	'KUBE-PORTALS-HOST'	-j RETURN
`}
	p := &Proxier{iptables: ipt}
	args := []string{"-m", "comment", "--comment", "old service", "!", "-s", "10.0.0.1/32", "-j", "DROP"}
	ipt.EnsureRule(iptables.Append, iptables.TableNAT, iptablesHostPortalChain, args...)
	ipt.EnsureRule(iptables.Append, iptables.TableNAT, iptablesHostPortalChain, "-j", "RETURN")
	if err := p.cleanupOrphanedRules(); err != nil {
		t.Fatal(err)
	}
	if len(ipt.rules[iptables.TableNAT][iptablesHostPortalChain]) != 0 {
		t.Fatal("orphan after unrelated rules was not removed with its original arguments")
	}
}

func BenchmarkReconcilePortalRules(b *testing.B) {
	for _, count := range []int{0, 904} {
		b.Run(fmt.Sprintf("unrelated=%d", count), func(b *testing.B) {
			ipt := &reconcileIPTables{fakeIPTables: newFakeIPTables()}
			name := proxy.ServicePortName{NamespacedName: types.NamespacedName{Namespace: "active", Name: "redis"}, Port: "tcp"}
			info := &ServiceInfo{portal: portal{ip: net.ParseIP("10.96.0.12"), port: 6379}, protocol: v1.ProtocolTCP, proxyPort: 40000}
			p := &Proxier{iptables: ipt, listenIP: net.ParseIP("169.254.96.16"), serviceMap: map[proxy.ServicePortName]*ServiceInfo{name: info}}
			args := p.iptablesHostPortalArgs(info.portal.ip, false, info.portal.port, info.protocol, p.listenIP, info.proxyPort, name)
			ipt.natRules = strings.Repeat("-A OTHER -p tcp -m comment --comment \"unrelated service\" -j ACCEPT\n", count) +
				strings.Repeat("-A "+string(iptablesHostPortalChain)+" "+strings.Join(args, " ")+"\n", 88)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := p.cleanupOrphanedRules(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
