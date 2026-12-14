package controllers

import (
	"context"
	"testing"
	"time"

	"golang.org/x/exp/slices"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// TestLegacyImagePullSecretControllerSync_DeletionPaths exercises the finalizer-removal
// logic in sync(), including the case (OCPBUGS-100179) where a secret has already
// transitioned out of the "token-secret.name" annotation state but still carries the
// openshift.io/legacy-token finalizer and a deletionTimestamp.
func TestLegacyImagePullSecretControllerSync_DeletionPaths(t *testing.T) {
	now := metav1.Now()

	mkSecret := func(opts ...func(*corev1.Secret)) *corev1.Secret {
		s := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns1",
				Name:      "dockercfg-abc",
			},
			Type: corev1.SecretTypeDockercfg,
		}
		for _, f := range opts {
			f(s)
		}
		return s
	}

	// mkTokenSecret is the legacy token secret that a legacy managed image pull
	// secret points at via the token-secret.name annotation. sync() is expected
	// to delete it before clearing the finalizer.
	mkTokenSecret := func() *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns1",
				Name:      "token-abc",
			},
			Type: corev1.SecretTypeServiceAccountToken,
		}
	}

	withFinalizer := func(s *corev1.Secret) {
		s.Finalizers = append(s.Finalizers, "openshift.io/legacy-token")
	}
	withDeletionTimestamp := func(s *corev1.Secret) {
		s.DeletionTimestamp = &now
	}
	withTokenAnnotation := func(s *corev1.Secret) {
		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations["openshift.io/token-secret.name"] = "token-abc"
	}

	testCases := []struct {
		name string
		// object stored in the API server
		secret *corev1.Secret
		// object returned by the informer lister (nil → same as secret)
		cachedSecret *corev1.Secret
		// whether the paired legacy token secret exists in the API server
		seedTokenSecret bool
		// omit the secret itself from the API server, leaving it only in the
		// informer cache, so that the finalizer patch returns NotFound
		omitSecretFromAPI bool
		// finalizers expected on the secret after sync (nil → none)
		wantFinalizers []string
		// whether the paired legacy token secret must be gone after sync
		wantTokenSecretDeleted bool
		wantErr                bool
	}{
		{
			// Core fix for OCPBUGS-100179: a secret that has deletionTimestamp set and
			// the legacy-token finalizer but lacks the token-secret.name annotation
			// (i.e. has already transitioned to the "bound" auth type) must have its
			// finalizer removed so that namespace deletion can complete.
			name:   "stuck secret: deletionTimestamp set, finalizer present, no token-secret.name annotation",
			secret: mkSecret(withDeletionTimestamp, withFinalizer),
		},
		{
			// The paired token secret must actually be deleted, not merely skipped
			// because it happens to be absent.
			name:                   "normal deletion: deletionTimestamp set, finalizer and annotation both present",
			secret:                 mkSecret(withDeletionTimestamp, withFinalizer, withTokenAnnotation),
			seedTokenSecret:        true,
			wantTokenSecretDeleted: true,
		},
		{
			// A token secret that is already gone must not fail the sync: the Delete
			// swallows NotFound and the finalizer is still cleared.
			name:            "normal deletion with token secret already gone",
			secret:          mkSecret(withDeletionTimestamp, withFinalizer, withTokenAnnotation),
			seedTokenSecret: false,
		},
		{
			// The index arithmetic in the JSON Patch is the core of this change, so
			// pin the contract when legacy-token is not at index 0: it is removed and
			// the unrelated finalizer survives untouched.
			name: "sibling finalizers: legacy-token removed at index > 0, other finalizer survives",
			secret: mkSecret(withDeletionTimestamp, func(s *corev1.Secret) {
				s.Finalizers = []string{"example.com/other", "openshift.io/legacy-token"}
			}),
			wantFinalizers: []string{"example.com/other"},
		},
		{
			name:   "deletion already complete: deletionTimestamp set, finalizer already gone",
			secret: mkSecret(withDeletionTimestamp),
		},
		{
			// The secret finished deleting between the cache read and the patch.
			// There is nothing left to unblock, so NotFound is swallowed rather
			// than requeued: returning it would only log a transient error.
			name:              "secret already gone: finalizer patch returns NotFound",
			secret:            mkSecret(withDeletionTimestamp, withFinalizer),
			omitSecretFromAPI: true,
		},
		{
			// The JSON Patch "test" op verifies the finalizer is still at the cached index
			// before removing it. If the cache is stale (finalizers differ), the patch
			// fails and sync() should return an error so the item is requeued.
			name:           "cache stale: cached finalizer index does not match live object",
			secret:         mkSecret(withDeletionTimestamp, withFinalizer),
			cachedSecret:   mkSecret(withDeletionTimestamp, func(s *corev1.Secret) { s.Finalizers = []string{"other", "openshift.io/legacy-token"} }),
			wantErr:        true,
			wantFinalizers: []string{"openshift.io/legacy-token"},
		},
		{
			// The case above is rejected because the cached index is out of range on
			// the live object, which a bare "remove" would also catch. This one is
			// what the "test" op actually exists for: the cached index (0) is in
			// range, but holds a different finalizer on the live object. Without the
			// "test" op the "remove" would silently delete the unrelated finalizer
			// and report success.
			name:   "cache stale: cached index in range but holds a different finalizer",
			secret: mkSecret(withDeletionTimestamp, func(s *corev1.Secret) { s.Finalizers = []string{"example.com/other"} }),
			cachedSecret: mkSecret(withDeletionTimestamp, func(s *corev1.Secret) {
				s.Finalizers = []string{"openshift.io/legacy-token", "example.com/other"}
			}),
			wantErr:        true,
			wantFinalizers: []string{"example.com/other"},
		},
	}

	ctx := context.Background()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cachedSecret == nil {
				tc.cachedSecret = tc.secret
			}
			var objects []runtime.Object
			if !tc.omitSecretFromAPI {
				objects = append(objects, tc.secret)
			}
			if tc.seedTokenSecret {
				objects = append(objects, mkTokenSecret())
			}
			client := fake.NewClientset(objects...)
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if err := indexer.Add(tc.cachedSecret); err != nil {
				t.Fatal(err)
			}
			c := legacyImagePullSecretController{
				client:  client,
				secrets: listers.NewSecretLister(indexer),
			}
			err := c.sync(ctx, tc.secret.Namespace+"/"+tc.secret.Name)
			if (err != nil) != tc.wantErr {
				t.Fatalf("sync() error = %v, wantErr %v", err, tc.wantErr)
			}
			// A rejected patch must leave the live finalizer list untouched, so the
			// assertion below runs for wantErr cases too. It is skipped only when the
			// secret was deliberately omitted from the API server and so cannot be read
			// back.
			if tc.omitSecretFromAPI {
				return
			}
			actual, err := client.CoreV1().Secrets(tc.secret.Namespace).Get(ctx, tc.secret.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(actual.Finalizers, tc.wantFinalizers) {
				t.Errorf("finalizers after sync = %v, want %v", actual.Finalizers, tc.wantFinalizers)
			}
			if tc.wantTokenSecretDeleted {
				_, err := client.CoreV1().Secrets("ns1").Get(ctx, "token-abc", metav1.GetOptions{})
				if !errors.IsNotFound(err) {
					t.Errorf("paired token secret ns1/token-abc: got err %v, want NotFound (sync must delete it)", err)
				}
			}
		})
	}
}

// TestNeedsLegacyImagePullSecretSync table-tests the informer filter predicate
// directly. The predicate is pure, so it is asserted on its return value rather
// than observed through an informer: the previous informer-based version read
// c.queue after HasSynced, which does not cover event-handler delivery, so a
// regressed filter could have passed the negative cases silently.
func TestNeedsLegacyImagePullSecretSync(t *testing.T) {
	now := metav1.Now()

	testCases := []struct {
		name string
		obj  any
		want bool
	}{
		{
			name: "stuck secret: deletionTimestamp, finalizer, no annotation",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:         "ns1",
					Name:              "dockercfg-stuck",
					Finalizers:        []string{"openshift.io/legacy-token"},
					DeletionTimestamp: &now,
				},
				Type: corev1.SecretTypeDockercfg,
			},
			want: true,
		},
		{
			name: "stuck secret with sibling finalizers",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:         "ns1",
					Name:              "dockercfg-stuck-sibling",
					Finalizers:        []string{"example.com/other", "openshift.io/legacy-token"},
					DeletionTimestamp: &now,
				},
				Type: corev1.SecretTypeDockercfg,
			},
			want: true,
		},
		{
			name: "live secret with annotation",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   "ns1",
					Name:        "dockercfg-legacy",
					Annotations: map[string]string{"openshift.io/token-secret.name": "token-abc"},
				},
				Type: corev1.SecretTypeDockercfg,
			},
			want: true,
		},
		{
			name: "deleting secret with annotation but no finalizer",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:         "ns1",
					Name:              "dockercfg-annotated",
					Annotations:       map[string]string{"openshift.io/token-secret.name": "token-abc"},
					DeletionTimestamp: &now,
				},
				Type: corev1.SecretTypeDockercfg,
			},
			want: true,
		},
		{
			name: "live secret, finalizer but no annotation, no deletionTimestamp",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:  "ns1",
					Name:       "dockercfg-bound",
					Finalizers: []string{"openshift.io/legacy-token"},
				},
				Type: corev1.SecretTypeDockercfg,
			},
			want: false,
		},
		{
			// The deleting-secret branch keys on our finalizer specifically, not on
			// the presence of any finalizer: a secret being deleted while holding
			// only someone else's finalizer is none of this controller's business.
			name: "deleting secret with an unrelated finalizer only",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:         "ns1",
					Name:              "dockercfg-other-finalizer",
					Finalizers:        []string{"example.com/other"},
					DeletionTimestamp: &now,
				},
				Type: corev1.SecretTypeDockercfg,
			},
			want: false,
		},
		{
			name: "deleting secret with neither finalizer nor annotation",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:         "ns1",
					Name:              "dockercfg-plain",
					DeletionTimestamp: &now,
				},
				Type: corev1.SecretTypeDockercfg,
			},
			want: false,
		},
		{
			name: "wrong secret type",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:   "ns1",
					Name:        "opaque-secret",
					Annotations: map[string]string{"openshift.io/token-secret.name": "token-abc"},
				},
				Type: corev1.SecretTypeOpaque,
			},
			want: false,
		},
		{
			name: "wrong secret type, deleting with finalizer",
			obj: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:         "ns1",
					Name:              "opaque-stuck",
					Finalizers:        []string{"openshift.io/legacy-token"},
					DeletionTimestamp: &now,
				},
				Type: corev1.SecretTypeOpaque,
			},
			want: false,
		},
		{
			name: "not a secret",
			obj:  &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "cm"}},
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := needsLegacyImagePullSecretSync(tc.obj); got != tc.want {
				t.Errorf("needsLegacyImagePullSecretSync() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLegacyImagePullSecretControllerEnqueues checks the constructor connects
// the event path end to end: a secret passing the filter reaches the workqueue
// under the key sync() expects. It polls rather than sampling once after
// HasSynced, so it fails closed.
//
// It does not pin which predicate is wired in: the fixture is positive, so any
// permissive FilterFunc passes. Doing that would need a negative fixture, which
// is the racy pattern this test replaced. See TestNeedsLegacyImagePullSecretSync
// for the predicate itself.
func TestLegacyImagePullSecretControllerEnqueues(t *testing.T) {
	now := metav1.Now()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "ns1",
			Name:              "dockercfg-stuck",
			Finalizers:        []string{"openshift.io/legacy-token"},
			DeletionTimestamp: &now,
		},
		Type: corev1.SecretTypeDockercfg,
	}

	client := fake.NewClientset(secret)
	factory := informers.NewSharedInformerFactory(client, 0)
	secretInformer := factory.Core().V1().Secrets()

	c := NewLegacyImagePullSecretController(client, secretInformer)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), secretInformer.Informer().HasSynced) {
		t.Fatal("informer cache never synced")
	}

	err := wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
		return c.queue.Len() > 0, nil
	})
	if err != nil {
		t.Fatalf("secret was never enqueued: %v", err)
	}

	key, _ := c.queue.Get()
	defer c.queue.Done(key)
	if want := "ns1/dockercfg-stuck"; key != want {
		t.Errorf("queue got key %q, want %q", key, want)
	}
}
