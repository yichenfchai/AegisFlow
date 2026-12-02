/** Kubernetes cluster and workload management; every endpoint is admin-only. */
import { apiRequest } from '@/stores/session'

export type K8sWorkloadKind = 'deployment' | 'statefulset' | 'daemonset'

export interface K8sCluster {
  id: string
  name: string
  apiServer: string
  status: 'active' | 'disabled'
  lastCheckAt: number
  lastCheckOk: boolean
  lastCheckDetail: string
  createdAt: number
  updatedAt: number
}

export interface K8sClusterInput {
  name: string
  apiServer: string
  token: string
  caPem?: string
}

export interface K8sClusterCheck {
  cluster: K8sCluster
  reachable: boolean
  error?: string
}

export interface K8sNamespace {
  name: string
  status: string
}

export interface K8sWorkload {
  kind: K8sWorkloadKind
  namespace: string
  name: string
  desiredReplicas: number
  readyReplicas: number
  available: boolean
  images: string[]
}

export interface K8sPod {
  name: string
  namespace: string
  phase: string
  node: string
  ready: boolean
  restarts: number
}

const clusterPath = (clusterId: string) => `/k8s/clusters/${encodeURIComponent(clusterId)}`

export const k8sAPI = {
  listClusters: () => apiRequest<{ items: K8sCluster[] }>('/k8s/clusters'),
  createCluster: (input: K8sClusterInput) =>
    apiRequest<K8sCluster>('/k8s/clusters', {
      method: 'POST',
      body: JSON.stringify(input),
    }),
  getCluster: (clusterId: string) => apiRequest<K8sCluster>(clusterPath(clusterId)),
  deleteCluster: (clusterId: string) =>
    apiRequest<{ status: string }>(clusterPath(clusterId), { method: 'DELETE' }),
  checkCluster: (clusterId: string) =>
    apiRequest<K8sClusterCheck>(`${clusterPath(clusterId)}/check`, { method: 'POST' }),
  namespaces: (clusterId: string) =>
    apiRequest<{ items: K8sNamespace[] }>(`${clusterPath(clusterId)}/namespaces`),
  workloads: (clusterId: string, namespace: string, kind: K8sWorkloadKind) =>
    apiRequest<{ items: K8sWorkload[] }>(
      `${clusterPath(clusterId)}/namespaces/${encodeURIComponent(namespace)}/workloads?kind=${kind}`,
    ),
  pods: (clusterId: string, namespace: string) =>
    apiRequest<{ items: K8sPod[] }>(
      `${clusterPath(clusterId)}/namespaces/${encodeURIComponent(namespace)}/pods`,
    ),
  restartWorkload: (clusterId: string, namespace: string, kind: K8sWorkloadKind, name: string) =>
    apiRequest<{ status: string }>(
      `${clusterPath(clusterId)}/namespaces/${encodeURIComponent(namespace)}/workloads/${kind}/${encodeURIComponent(name)}/restart`,
      { method: 'POST' },
    ),
  scaleWorkload: (
    clusterId: string,
    namespace: string,
    kind: 'deployment' | 'statefulset',
    name: string,
    replicas: number,
  ) =>
    apiRequest<{ status: string }>(
      `${clusterPath(clusterId)}/namespaces/${encodeURIComponent(namespace)}/workloads/${kind}/${encodeURIComponent(name)}/scale`,
      { method: 'POST', body: JSON.stringify({ replicas }) },
    ),
  podLogs: (clusterId: string, namespace: string, pod: string, tailLines = 200) =>
    apiRequest<{ pod: string; logs: string }>(
      `${clusterPath(clusterId)}/namespaces/${encodeURIComponent(namespace)}/pods/${encodeURIComponent(pod)}/logs?tailLines=${tailLines}`,
    ),
}
