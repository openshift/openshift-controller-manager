package controllers

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/exp/slices"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

const legacyImagePullSecretControllerFieldManager = "openshift.io/image-registry-pull-secrets_legacy-token-secrets-controller"

type legacyImagePullSecretController struct {
	client     kubernetes.Interface
	secrets    listers.SecretLister
	cacheSyncs []cache.InformerSynced
	queue      workqueue.RateLimitingInterface
}

// needsLegacyImagePullSecretSync is the informer FilterFunc for this
// controller: it reports whether obj is an image pull secret that sync() has
// anything to do with.
//
// It is a package-level function rather than a closure so that it can be
// table-tested directly as the pure predicate it is, without standing up an
// informer to observe it indirectly.
func needsLegacyImagePullSecretSync(obj any) bool {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return false
	}
	if secret.Type != corev1.SecretTypeDockercfg {
		// not an image pull secret
		return false
	}
	// A secret being deleted that still carries the finalizer must reach
	// sync() even after the token-secret.name annotation has been removed
	// (i.e. the secret has transitioned to the "bound" auth type but the
	// finalizer was never cleared). Without this, sync() is never invoked
	// and namespaces are stuck in Terminating indefinitely.
	if !secret.DeletionTimestamp.IsZero() && slices.Contains(secret.Finalizers, "openshift.io/legacy-token") {
		return true
	}
	if _, ok = secret.Annotations["openshift.io/token-secret.name"]; !ok {
		// does not appear to be a legacy managed image pull secret
		return false
	}
	return true
}

func NewLegacyImagePullSecretController(client kubernetes.Interface, secrets informers.SecretInformer) *legacyImagePullSecretController {
	c := &legacyImagePullSecretController{
		client:     client,
		secrets:    secrets.Lister(),
		cacheSyncs: []cache.InformerSynced{secrets.Informer().HasSynced},
		queue:      workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "legacy-image-pull-secrets"),
	}
	secrets.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: needsLegacyImagePullSecretSync,
		Handler: cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj any) {
				key, err := cache.MetaNamespaceKeyFunc(obj)
				if err == nil {
					c.queue.Add(key)
				}
			},
			UpdateFunc: func(_ any, new any) {
				key, err := cache.MetaNamespaceKeyFunc(new)
				if err == nil {
					c.queue.Add(key)
				}
			},
			DeleteFunc: func(obj any) {
				key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
				if err == nil {
					c.queue.Add(key)
				}
			},
		},
	})
	return c
}

func (c *legacyImagePullSecretController) sync(ctx context.Context, key string) error {
	klog.V(4).InfoS("sync", "key", key)
	ns, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}
	secret, err := c.secrets.Secrets(ns).Get(name)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	if !secret.DeletionTimestamp.IsZero() {
		// legacy image pull secret is being deleted, delete the corresponding legacy token secret
		if slices.Contains(secret.Finalizers, "openshift.io/legacy-token") {
			t := secret.Annotations["openshift.io/token-secret.name"]
			if len(t) > 0 {
				err := c.client.CoreV1().Secrets(ns).Delete(ctx, t, metav1.DeleteOptions{})
				if err != nil && !errors.IsNotFound(err) {
					return err
				}
			}
			// Either no token secret was specified, or it was successfully deleted.
			// Remove the finalizer with a JSON Patch, not an Apply.
			//
			// Do not "fix" this back into an Apply. The previous unforced Apply
			// also carried InternalRegistryAuthTokenTypeAnnotation, which this
			// controller no longer owns once the secret has transitioned to the
			// "bound" auth type -- the bound controller took that field over. The
			// apply was therefore rejected with a 409 conflict and the finalizer
			// removal was discarded along with it. Forcing the apply would not be
			// a fix either: when legacy-token is the only finalizer the slice is
			// nil, and omitempty drops the field from the request body entirely,
			// so SSA never clears it.
			//
			// A JSON Patch stakes no ownership claim and names the field
			// explicitly, so neither failure can recur. The "test" op makes the
			// patch atomic against a stale cache: if the finalizer is no longer at
			// the index we read, the patch fails and the key is requeued rather
			// than removing some other controller's finalizer. This mirrors the
			// rollback controller's approach.
			index := slices.Index(secret.Finalizers, "openshift.io/legacy-token")
			patchData := []byte(fmt.Sprintf(`[`+
				`{"op":"test","path":"/metadata/finalizers/%d","value":"openshift.io/legacy-token"},`+
				`{"op":"remove","path":"/metadata/finalizers/%[1]d"}`+
				`]`, index))
			if _, err := c.client.CoreV1().Secrets(ns).Patch(ctx, name, types.JSONPatchType, patchData, metav1.PatchOptions{}); err != nil {
				if errors.IsNotFound(err) {
					// The secret is already gone, so the deletion this finalizer was
					// blocking has completed. Requeuing would only cost a transient
					// error log; the informer catches up either way.
					return nil
				}
				return err
			}
			klog.V(1).InfoS("removed legacy token finalizer from image pull secret being deleted", "ns", ns, "secret", name)
			return nil
		}
		// finalizer has already been removed, nothing to do, delete in progress
		return nil
	}
	patch := applycorev1.Secret(name, ns).
		WithAnnotations(map[string]string{InternalRegistryAuthTokenTypeAnnotation: AuthTokenTypeLegacy}).
		WithFinalizers("openshift.io/legacy-token")

	_, err = c.client.CoreV1().Secrets(ns).Apply(ctx, patch, metav1.ApplyOptions{Force: true, FieldManager: legacyImagePullSecretControllerFieldManager})
	return err
}

func (c *legacyImagePullSecretController) Run(ctx context.Context, workers int) {
	defer runtime.HandleCrash()
	defer c.queue.ShutDown()
	const name = "openshift.io/internal-image-registry-pull-secrets_legacy-image-pull-secret"
	klog.InfoS("Starting controller", "name", name)
	if !cache.WaitForNamedCacheSync(name, ctx.Done(), c.cacheSyncs...) {
		return
	}
	for i := 0; i < workers; i++ {
		go wait.UntilWithContext(ctx, c.runWorker, time.Second)
	}
	klog.InfoS("Started controller", "name", name)
	<-ctx.Done()
	klog.InfoS("Shutting down controller", "name", name)
}

func (c *legacyImagePullSecretController) runWorker(ctx context.Context) {
	for c.processNextWorkItem(ctx) {
	}
}

func (c *legacyImagePullSecretController) processNextWorkItem(ctx context.Context) bool {
	key, quit := c.queue.Get()
	if quit {
		return false
	}
	defer c.queue.Done(key)
	err := c.sync(ctx, key.(string))
	if err == nil {
		c.queue.Forget(key)
		return true
	}
	runtime.HandleError(fmt.Errorf("%v failed with : %v", key, err))
	c.queue.AddRateLimited(key)
	return true
}
