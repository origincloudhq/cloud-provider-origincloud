package provider

import (
	"context"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestTheClusterUIDIsKubeSystems(t *testing.T) {
	client := fake.NewClientset()
	identity := &kubeIdentity{client: client}
	if _, err := identity.ClusterUID(context.Background()); err == nil {
		t.Fatal("no error without the namespace")
	}
	ns := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "the-uid"}}
	if _, err := client.CoreV1().Namespaces().Create(context.Background(), ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if uid, err := identity.ClusterUID(context.Background()); err != nil || uid != "the-uid" {
			t.Fatalf("ClusterUID = %q, %v", uid, err)
		}
	}
}
