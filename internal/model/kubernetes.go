package model

import (
	"fmt"
	"hash/fnv"
)

// Kubernetes identity for the simulated estate.
//
// The shape matters more than the names. A pod is the unit an operator acts on:
// it has a namespace, a node, a deployment that owns it and a container that has
// its own CPU and memory. Without those, "the deploy made a new pod" and "this
// replica is the sick one" are unanswerable, and a `kubectl` line in the deploy
// log describes a cluster that emits nothing.
//
// Two services are deliberately *not* pods: mail01 is a host of its own (its
// node-exporter-style series are the ones a host exports) and ticketing is a
// bought SaaS that is reached over an API. Both asymmetries are exercises.

// ServiceKubeState is the collector that reports object state. Like the postfix
// exporter on mail01 it is a separate scrape target with its own service name,
// because that is what a cluster actually runs: kube-state-metrics watches the
// API server and knows nothing about the applications' own metrics.
const ServiceKubeState = "kube-state-metrics"

// ClusterNodes are the nodes of the simulated cluster, in `plan` order.
func ClusterNodes() []string { return []string{"shop-node-1", "shop-node-2"} }

// ClusterNamespace is where the shop's workloads run.
const ClusterNamespace = "shop"

// PodServices lists the services that run as a pod, in emission order.
func PodServices() []string {
	return []string{
		ServiceShopWeb, ServiceShopAPI, ServiceCatalog, ServiceCart,
		ServiceCheckout, ServiceCustomerAccount, ServiceNewsletter, ServiceMailRelay,
		ServicePostgres, ServiceDelivery,
	}
}

// IsPod reports whether a service runs inside the cluster.
func IsPod(service string) bool {
	for _, s := range PodServices() {
		if s == service {
			return true
		}
	}
	return service == ServiceKubeState
}

// PodName is the name a ReplicaSet would give a pod of this deployment at this
// version: <deployment>-<replicaset hash>-<pod suffix>. The hash of the version
// is what makes a release a new pod, which is what a deploy *is*.
func PodName(service, version string) string {
	if !IsPod(service) {
		return ""
	}
	rs := fnv.New32a()
	_, _ = rs.Write([]byte(service))
	_, _ = rs.Write([]byte{0})
	_, _ = rs.Write([]byte(version))
	hash := rs.Sum32()
	suffix := fnv.New32a()
	_, _ = suffix.Write([]byte(service))
	_, _ = suffix.Write([]byte{0})
	_, _ = suffix.Write([]byte(version))
	_, _ = suffix.Write([]byte("pod"))
	return fmt.Sprintf("%s-%08x-%s", service, hash, podSuffix(suffix.Sum32()))
}

// podSuffix renders the five characters Kubernetes appends to a pod name. The
// alphabet avoids the letters that make a generated name ambiguous when read
// aloud, which is why the real one does too.
func podSuffix(h uint32) string {
	const alphabet = "bcdfghjklmnpqrstvwxz2456789"
	out := make([]byte, 5)
	for i := range out {
		out[i] = alphabet[(h>>(uint(i)*5))%uint32(len(alphabet))]
	}
	return string(out)
}

// PodNode returns the node a pod is scheduled on. It is derived from the service
// so a run is reproducible, and it is stable across versions because a rescheduled
// pod is a different event that this story does not tell.
func PodNode(service string) string {
	if !IsPod(service) {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(service))
	nodes := ClusterNodes()
	return nodes[int(h.Sum32())%len(nodes)]
}

// PodNamespace is the namespace a service's pods live in. The cluster's own
// collectors run in kube-system, which is where a reader would look for them.
func PodNamespace(service string) string {
	if service == ServiceKubeState {
		return "kube-system"
	}
	return ClusterNamespace
}

// DeploymentName is the workload that owns the pods of a service.
func DeploymentName(service string) string { return service }

// KubernetesAttrs are the resource attributes a pod carries once a collector has
// enriched it. They are on the resource and not on each point because they
// describe the process, and because that is what the `k8sattributes` processor
// does before the data reaches the backend.
func KubernetesAttrs(service, version string) []Attr {
	if !IsPod(service) {
		return nil
	}
	pod := PodName(service, version)
	return []Attr{
		{Key: "k8s.cluster.name", Val: "shop-lab"},
		{Key: "k8s.namespace.name", Val: PodNamespace(service)},
		{Key: "k8s.pod.name", Val: pod},
		{Key: "k8s.node.name", Val: PodNode(service)},
		{Key: "k8s.deployment.name", Val: DeploymentName(service)},
		{Key: "k8s.container.name", Val: service},
	}
}

// Attr is one resource attribute; it mirrors emit.Attr so that the identity can
// live in this package without importing the emitter.
type Attr struct {
	Key string
	Val any
}
