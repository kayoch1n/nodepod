/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"maps"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	batchv1 "github.com/kayoch1n/nodepod/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NodePodReconciler reconciles a NodePod object
type NodePodReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

const (
	typeProgressing  = "Progressing"
	typeServiceReady = "ServiceReady"
)

var (
	labelManagedBy = batchv1.GroupVersion.String() + "/managed-by"
	labelPodName   = batchv1.GroupVersion.String() + "/pod-name"
	fieldSpecType  = "spec.type"
)

// +kubebuilder:rbac:groups=batch.my.domain,resources=nodepods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch.my.domain,resources=nodepods/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=batch.my.domain,resources=nodepods/finalizers,verbs=update

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the NodePod object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/reconcile
func (r *NodePodReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var np batchv1.NodePod
	if err := r.Get(ctx, req.NamespacedName, &np); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("NodePod resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get NodePod")
		return ctrl.Result{}, err
	}

	if len(np.Status.Conditions) == 0 {
		meta.SetStatusCondition(&np.Status.Conditions, metav1.Condition{
			Type:    typeProgressing,
			Status:  metav1.ConditionTrue,
			Reason:  "Reconciling",
			Message: "Starting reconciliation",
		})
		if err := r.Status().Update(ctx, &np); err != nil {
			log.Error(err, "Failed to update NodePod status")
			return ctrl.Result{}, err
		}
		if err := r.Get(ctx, req.NamespacedName, &np); err != nil {
			log.Error(err, "Failed to get NodePod after status update")
			return ctrl.Result{}, err
		}
	}

	if len(np.Spec.Selector) == 0 {
		log.Info("No selector specified in NodePod spec")
		return ctrl.Result{}, nil
	}

	if len(np.Spec.ServicePorts) == 0 {
		log.Info("No servicePorts specified in NodePod spec")
		return ctrl.Result{}, nil
	}

	var pods corev1.PodList
	podOptions := []client.ListOption{
		client.InNamespace(req.Namespace),
		client.MatchingLabels(np.Spec.Selector),
	}
	if err := r.List(ctx, &pods, podOptions...); err != nil {
		log.Error(err, "Failed to list Pods")
		return ctrl.Result{}, err
	} else if pods.Size() == 0 {
		log.Info("No Pods found for NodePod")
		return ctrl.Result{}, nil
	}

	var services corev1.ServiceList
	svcOptions := []client.ListOption{
		client.InNamespace(req.Namespace),
		client.MatchingLabels{labelManagedBy: np.Name},
		client.MatchingFields{fieldSpecType: string(corev1.ServiceTypeNodePort)},
	}
	if err := r.List(ctx, &services, svcOptions...); err != nil {
		log.Error(err, "Failed to list Services")
		return ctrl.Result{}, err
	}

	// podNames := mapset.NewSet(slices.Collect(func(yield func(string) bool) {
	// 	for _, pod := range pods.Items {
	// 		if !yield(pod.Name) {
	// 			return
	// 		}
	// 	}
	// })...)

	podServices := maps.Collect(func(yield func(string, corev1.Service) bool) {
		for _, svc := range services.Items {
			podName, ok := svc.Labels[labelPodName]
			if !ok {
				log.Info("Service missing pod-name label, skipping", "service", svc.Name)
				continue
			}
			if !yield(podName, svc) {
				return
			}
		}
	})

	// for podName, svc := range podServices {
	// 	if !podNames.Contains(podName) {
	// 		log.Info("Deleting Service for non-existent Pod", "service", svc.Name, "pod", podName)
	// 		if err := r.Delete(ctx, &svc); err != nil {
	// 			log.Error(err, "Failed to delete Service", "service", svc.Name)
	// 			return ctrl.Result{}, err
	// 		}
	// 		delete(podServices, podName)
	// 	}
	// }

	meta.SetStatusCondition(&np.Status.Conditions, metav1.Condition{
		Type:    typeServiceReady,
		Status:  metav1.ConditionUnknown,
		Reason:  "Reconciling",
		Message: "Ensuring Services are created for Pods",
	})

	for _, pod := range pods.Items {
		if _, exists := podServices[pod.Name]; !exists {
			log.Info("creating Service for Pod", "pod", pod.Name)
			svc := genNodePortService(&pod, &np)
			if err := r.Create(ctx, svc); err != nil {
				log.Error(err, "Failed to create Service for Pod", "pod", pod.Name)
				return ctrl.Result{}, err
			}
		}
	}

	meta.SetStatusCondition(&np.Status.Conditions, metav1.Condition{
		Type:    typeServiceReady,
		Status:  metav1.ConditionTrue,
		Reason:  "Reconciled",
		Message: "All Services are created for Pods",
	})

	return ctrl.Result{}, nil
}

func genNodePortService(pod *corev1.Pod, nodepod *batchv1.NodePod) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nodepod-svc-" + pod.Name,
			Namespace: pod.Namespace,
			Labels: map[string]string{
				labelManagedBy: nodepod.Name,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "v1",
					Kind:       "Pod",
					Name:       pod.Name,
					UID:        pod.UID,
					Controller: ptr.To(true),
				},
			},
		},

		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Selector: map[string]string{
				appsv1.StatefulSetPodNameLabel: pod.Name,
			},
			Ports: nodepod.Spec.ServicePorts,
		},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *NodePodReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&batchv1.NodePod{}).
		Named("nodepod").
		Complete(r)
}
