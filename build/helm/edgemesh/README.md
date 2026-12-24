# EdgeMesh app

Visit https://edgemesh.netlify.app/reference/config-items.html#helm-configuration for more configuration information.

访问 https://edgemesh.netlify.app/zh/reference/config-items.html#helm-配置 以了解更多的配置信息。

## Agent CPU limits and upgrade

Run the examples from the repository root. A release named `edgemesh` creates two DaemonSets.

| DaemonSet | Eligible nodes | CPU limit | Helm value |
|---|---|---|---|
| `edgemesh-agent-cloud` | `node-role.kubernetes.io/control-plane` or `node-role.kubernetes.io/master` present | 4 | `agent.cloudCpuLimit` |
| `edgemesh-agent-edge` | Neither label present | 1 | `agent.resources.limits.cpu` |

Both use `agent.resources.requests` and `agent.resources.limits.memory`. Each role intersects with
`agent.nodeSelector` and every alternative of the configured required node affinity. Both roles keep
custom affinity and tolerations. Only cloud adds `NoSchedule` tolerations for the two control-plane
role keys. The agents use Pod anti-affinity within their namespace to avoid sharing a host with an
existing agent. Check that target nodes have distinct `kubernetes.io/hostname` labels.

For example, override only the CPU limits with
`--set agent.cloudCpuLimit=3,agent.resources.limits.cpu=750m`.

**Migration from a single DaemonSet requires a maintenance window.** Wait for the old
`<release>-agent` Pods to exit before upgrading. Preserve existing values, including the PSK,
relay nodes and API settings. If reusing old values, set `agent.cloudCpuLimit=4` explicitly.
Verify one Ready agent per eligible node using `kubectl get pods -n kubeedge -l kubeedge=edgemesh-agent -o wide`.

## Install

```
helm install edgemesh --namespace kubeedge \
--set agent.psk=<your psk string> \
--set agent.relayNodes[0].nodeName=<your node name>,agent.relayNodes[0].advertiseAddress=<your advertise address list> \
./build/helm/edgemesh.tgz
```

**Install examples:**

You need to generate a PSK cipher first, please refer to: https://edgemesh.netlify.app/guide/security.html

Start with a relay node:
```
helm install edgemesh --namespace kubeedge \
--set agent.psk=<your psk string> \
--set agent.relayNodes[0].nodeName=k8s-master,agent.relayNodes[0].advertiseAddress="{1.1.1.1}" \
./build/helm/edgemesh.tgz
```

Start with two relay nodes:
```
helm install edgemesh --namespace kubeedge \
--set agent.psk=<your psk string> \
--set agent.relayNodes[0].nodeName=k8s-master,agent.relayNodes[0].advertiseAddress="{1.1.1.1}" \
--set agent.relayNodes[1].nodeName=ke-edge1,agent.relayNodes[1].advertiseAddress="{2.2.2.2,3.3.3.3}" \
./build/helm/edgemesh.tgz
```

## Uninstall

```
helm uninstall edgemesh -n kubeedge
```

## Dayu managed runtime profile

The chart enables Dayu managed runtime by default and pairs it with the
same-revision `dayuhub/edgemesh-agent:v1.1` image. A normal Dayu v1.4 install
therefore needs no feature-specific values:

```
helm upgrade --install edgemesh ./build/helm/edgemesh \
--namespace kubeedge
```

Override `agent.modules.edgeProxy.managedRuntime.image` only for a private
registry. Unlabelled Dayu v1.3 JMES/NodePort Services remain on the legacy data
path while labelled Dayu v1.4 RuntimeServices use managed routing. Set
`agent.modules.edgeProxy.managedRuntime.enable=false` only to roll back to the
pre-managed validation behavior.
