package provider

import (
	"context"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
)

func TestKubeServicesAnnotateAndWarn(t *testing.T) {
	svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web", Annotations: map[string]string{"mine": "kept"}}}
	client := kubefake.NewClientset(svc)
	recorder := record.NewFakeRecorder(1)
	k := &kubeServices{client: client, recorder: recorder}

	if err := k.Annotate(context.Background(), svc, AnnotationDNSName, "nlb-1.lb.example.test"); err != nil {
		t.Fatal(err)
	}
	got, err := client.CoreV1().Services("shop").Get(context.Background(), "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Annotations[AnnotationDNSName] != "nlb-1.lb.example.test" || got.Annotations["mine"] != "kept" {
		t.Errorf("annotations = %v", got.Annotations)
	}

	k.Warn(svc, EventZoneWithoutPart, "no part in eu-central1-az2")
	if e := <-recorder.Events; !strings.HasPrefix(e, "Warning "+EventZoneWithoutPart+" ") {
		t.Errorf("event = %q", e)
	}
}
