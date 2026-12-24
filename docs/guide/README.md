# Getting Started

## Dependencies

[KubeEdge Dependencies](https://kubeedge.io/en/docs/#dependencies)

[KubeEdge >= v1.7.0](https://github.com/kubeedge/kubeedge/releases)

::: tip
- EdgeMesh isn't really depending on KubeEdge, it interacts with standard Kubernetes APIs only

- Regarding the fact that edge nodes may be isolated in different edge network, we are benefiting from [Edge Kube-API Endpoint](../guide/edge-kube-api.md) feature to simplify the setup
:::

## Prerequisites

- **Step 1**: Check node labels and taints

```shell
$ kubectl get nodes -o 'custom-columns=NAME:.metadata.name,LABELS:.metadata.labels,TAINTS:.spec.taints'
```

Each target node needs a distinct hostname label for agent anti-affinity. The cloud agent tolerates
the standard control-plane and master `NoSchedule` taints. Configure any other necessary tolerations
on the agent without changing cluster taints.

- **Step 2**: Add filter labels to Kubernetes API services

```shell
$ kubectl label services kubernetes service.edgemesh.kubeedge.io/service-proxy-name=""
```

Normally you don't want EdgeMesh to proxy the Kubernetes API service, so you need to add a filter label to it. For more information, please refer to [Service Filter](../advanced/hybird-proxy.md#service-filter).

- **Step 3**: Enable KubeEdge's Edge Kube-API Endpoint Service

Please refer to the documentation [Edge Kube-API Endpoint](../guide/edge-kube-api.md#quick-start) to enable this service.

## Install

We provide two ways to install EdgeMesh, you can choose one to deploy EdgeMesh according to your own situation.

For an existing single DaemonSet, read [Agent placement and upgrades](../managed-runtime.md#agent-placement-and-upgrades)
before switching. The cloud and edge CPU limits default to 4 and 1 respectively.
Verify exactly one Ready agent on each eligible node.

### Helm Install

- **Step 1**: Install Charts

Make sure you have installed Helm 3, then refer to: [Helm Deployment EdgeMesh Guide](https://github.com/dayu-autostreamer/dayu-edgemesh/blob/main/build/helm/edgemesh/README.md)

- **Step 2**: Check it out

```shell
$ helm ls -n kubeedge
$ kubectl get daemonsets -n kubeedge -l kubeedge=edgemesh-agent
$ kubectl get pods -n kubeedge -l kubeedge=edgemesh-agent -o wide
```

### Manual Install

- **Step 1**: Download EdgeMesh

```shell
$ git clone https://github.com/dayu-autostreamer/dayu-edgemesh.git
$ cd dayu-edgemesh
```

- **Step 2**: Create CRDs

```shell
$ kubectl apply -f build/crds/istio/
customresourcedefinition.apiextensions.k8s.io/destinationrules.networking.istio.io created
customresourcedefinition.apiextensions.k8s.io/gateways.networking.istio.io created
customresourcedefinition.apiextensions.k8s.io/virtualservices.networking.istio.io created
```

- **Step 3**: Deploy edgemesh-agent

```shell
$ kubectl apply -f build/agent/resources/
serviceaccount/edgemesh-agent created
clusterrole.rbac.authorization.k8s.io/edgemesh-agent created
clusterrolebinding.rbac.authorization.k8s.io/edgemesh-agent created
configmap/edgemesh-agent-cfg created
configmap/edgemesh-agent-psk created
daemonset.apps/edgemesh-agent-edge created
daemonset.apps/edgemesh-agent-cloud created
```

::: tip
Please set the relayNodes in build/agent/resources/04-configmap.yaml according to your K8s cluster and regenerate the PSK cipher.
:::

- **Step 4**: Check it out

```shell
$ kubectl get daemonsets -n kubeedge -l kubeedge=edgemesh-agent
$ kubectl get pods -n kubeedge -l kubeedge=edgemesh-agent -o wide
```
