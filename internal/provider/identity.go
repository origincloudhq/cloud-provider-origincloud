package provider

import (
	"context"
	"fmt"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Identity tells this cluster from every other, whatever their names.
type Identity interface {
	// ClusterUID returns the UID of the cluster's kube-system namespace,
	// which lasts as long as the cluster.
	ClusterUID(ctx context.Context) (string, error)
}

// kubeIdentity is Identity through the cluster's API, which it asks until it
// has an answer.
type kubeIdentity struct {
	client kubernetes.Interface

	mu  sync.Mutex
	uid string
}

func (k *kubeIdentity) ClusterUID(ctx context.Context) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.uid != "" {
		return k.uid, nil
	}
	ns, err := k.client.CoreV1().Namespaces().Get(ctx, metav1.NamespaceSystem, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading the cluster's UID, that of the namespace %s: %w", metav1.NamespaceSystem, err)
	}
	if ns.UID == "" {
		return "", fmt.Errorf("the namespace %s has no UID", metav1.NamespaceSystem)
	}
	k.uid = string(ns.UID)
	return k.uid, nil
}
