# 快速上手

## 依赖环境

[KubeEdge 所需的依赖](https://kubeedge.io/zh/docs/#dependencies)

[KubeEdge >= v1.7.0](https://github.com/kubeedge/kubeedge/releases)

::: tip
- EdgeMesh 并不依赖于 KubeEdge，它仅与标准 Kubernetes API 交互

- 鉴于边缘节点可能被割裂在不同边缘网络中的情况，我们借助于 [边缘 Kube-API 端点](../../zh/guide/edge-kube-api.md#快速上手) 功能以简化设置
:::

## 前置准备

- **步骤1**: 核对节点标签和污点

```shell
$ kubectl get nodes -o 'custom-columns=NAME:.metadata.name,LABELS:.metadata.labels,TAINTS:.spec.taints'
```

确认目标节点的 hostname 标签存在且各不相同，供 Agent 反亲和性使用。cloud Agent 已容忍
control-plane 和 master 的标准 `NoSchedule` 污点。其他必要的容忍配置应加在 Agent 上，无需移除集群污点。

- **步骤2**: 给 Kubernetes API 服务添加过滤标签

```shell
$ kubectl label services kubernetes service.edgemesh.kubeedge.io/service-proxy-name=""
```

正常情况下你不会希望 EdgeMesh 去代理 Kubernetes API 服务，因此需要给它添加过滤标签，更多信息请参考 [服务过滤](../../zh/advanced/hybird-proxy.md#服务过滤)。

- **步骤3**: 启用 KubeEdge 的边缘 Kube-API 端点服务

请参考文档 [边缘 Kube-API 端点](../../zh/guide/edge-kube-api.md#快速上手) 以启用此服务。

## 安装

我们提供了两种方式安装 EdgeMesh，你可以根据自己的情况二选一去部署 EdgeMesh。

从单 DaemonSet 升级时，先按 [Agent 放置与升级](../managed-runtime.md#agent-放置与升级) 完成切换准备。
cloud 和 edge 的 CPU 上限默认分别为 4 核和 1 核。确认每个目标节点只有一个就绪的 Agent。

### Helm 安装

- **步骤1**: 安装 Charts

确保你已经安装了 Helm 3，然后参考：[Helm 部署 EdgeMesh 指南](https://github.com/dayu-autostreamer/dayu-edgemesh/blob/main/build/helm/edgemesh/README.md)

- **步骤2**: 检验部署结果

```shell
$ helm ls -n kubeedge
$ kubectl get daemonsets -n kubeedge -l kubeedge=edgemesh-agent
$ kubectl get pods -n kubeedge -l kubeedge=edgemesh-agent -o wide
```

### 手动安装

- **步骤1**: 获取 EdgeMesh

```shell
$ git clone https://github.com/dayu-autostreamer/dayu-edgemesh.git
$ cd dayu-edgemesh
```

- **步骤2**: 安装 CRDs

```shell
$ kubectl apply -f build/crds/istio/
customresourcedefinition.apiextensions.k8s.io/destinationrules.networking.istio.io created
customresourcedefinition.apiextensions.k8s.io/gateways.networking.istio.io created
customresourcedefinition.apiextensions.k8s.io/virtualservices.networking.istio.io created
```

- **步骤3**: 部署 edgemesh-agent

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
请根据你的 K8s 集群设置 build/agent/resources/04-configmap.yaml 的 relayNodes，并重新生成 PSK 密码。
:::

- **步骤4**: 检验部署结果

```shell
$ kubectl get daemonsets -n kubeedge -l kubeedge=edgemesh-agent
$ kubectl get pods -n kubeedge -l kubeedge=edgemesh-agent -o wide
```
