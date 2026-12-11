package provider

import (
	"context"
	"encoding/json"
	"fmt"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
)

// Services tells a Service's owner what the provider did with it, on the
// Service itself.
type Services interface {
	// Warn records a Warning event on the Service.
	Warn(svc *v1.Service, reason, message string)
	// Annotate sets the annotation key of the Service to value.
	Annotate(ctx context.Context, svc *v1.Service, key, value string) error
}

// kubeServices are Services through the cluster's API.
type kubeServices struct {
	client   kubernetes.Interface
	recorder record.EventRecorder
}

func newKubeServices(client kubernetes.Interface, stop <-chan struct{}) *kubeServices {
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: client.CoreV1().Events("")})
	go func() {
		<-stop
		broadcaster.Shutdown()
	}()
	return &kubeServices{
		client:   client,
		recorder: broadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: ProviderName + "-cloud-provider"}),
	}
}

func (k *kubeServices) Warn(svc *v1.Service, reason, message string) {
	k.recorder.Event(svc, v1.EventTypeWarning, reason, message)
}

// Annotate patches the Service's annotation, with a merge patch that
// touches nothing else.
func (k *kubeServices) Annotate(ctx context.Context, svc *v1.Service, key, value string) error {
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{key: value}}})
	if err != nil {
		return err
	}
	_, err = k.client.CoreV1().Services(svc.Namespace).Patch(ctx, svc.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("setting the annotation %s of Service %s/%s: %w", key, svc.Namespace, svc.Name, err)
	}
	return nil
}
