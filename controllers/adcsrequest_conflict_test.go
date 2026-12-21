package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/djkormo/adcs-issuer/api/v1"
)

// countSubmissions counts the CSRs that the fake ADCS backend receives.
func countSubmissions(server *httptest.Server) *atomic.Int32 {
	var submissions atomic.Int32
	inner := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/certfnsh.asp" {
			submissions.Add(1)
		}
		inner.ServeHTTP(w, r)
	})
	return &submissions
}

// conflictingWrites makes the next `times` status writes of objects like `kind` fail with
// a real conflict: before each of them, it writes the object itself (as cert-manager
// would), so the reconcile's copy is out of date. `times` < 0 means every write.
func conflictingWrites(t *testing.T, fixture *adcsTestFixture, kind client.Object, times int) {
	underlying, ok := fixture.client.(client.WithWatch)
	require.True(t, ok)

	remaining := times
	intercepted := interceptor.NewClient(underlying, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if subResource == "status" && sameKind(obj, kind) && remaining != 0 {
				remaining--
				writeAsOtherController(t, ctx, c, obj)
			}
			return c.SubResource(subResource).Update(ctx, obj, opts...)
		},
	})
	fixture.adcsRequestReconciler.Client = intercepted
	fixture.certReconciler.Client = intercepted
}

func sameKind(obj, kind client.Object) bool {
	switch kind.(type) {
	case *cmapi.CertificateRequest:
		_, ok := obj.(*cmapi.CertificateRequest)
		return ok
	case *api.AdcsRequest:
		_, ok := obj.(*api.AdcsRequest)
		return ok
	}
	return false
}

// writeAsOtherController changes the stored copy of obj, so the resourceVersion that obj
// carries is out of date. For a CertificateRequest it adds the Approved condition, as the
// cert-manager approver does.
func writeAsOtherController(t *testing.T, ctx context.Context, c client.Client, obj client.Object) {
	key := client.ObjectKeyFromObject(obj)
	switch obj.(type) {
	case *cmapi.CertificateRequest:
		latest := &cmapi.CertificateRequest{}
		require.NoError(t, c.Get(ctx, key, latest))
		latest.Status.Conditions = append(latest.Status.Conditions, cmapi.CertificateRequestCondition{
			Type:   cmapi.CertificateRequestConditionApproved,
			Status: cmmeta.ConditionTrue,
			Reason: "cert-manager.io",
		})
		require.NoError(t, c.Status().Update(ctx, latest))
	case *api.AdcsRequest:
		latest := &api.AdcsRequest{}
		require.NoError(t, c.Get(ctx, key, latest))
		if latest.Annotations == nil {
			latest.Annotations = map[string]string{}
		}
		latest.Annotations["example.com/touched"] = "true"
		require.NoError(t, c.Update(ctx, latest))
	}
}

func newRequestPair(state api.State, id string) (*api.AdcsRequest, *cmapi.CertificateRequest) {
	ar := &api.AdcsRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "req1", Namespace: "default"},
		Spec: api.AdcsRequestSpec{
			CSRPEM:    []byte("csr-bytes"),
			IssuerRef: issuerRefFor("my-issuer"),
		},
		Status: api.AdcsRequestStatus{State: state, Id: id},
	}
	cr := &cmapi.CertificateRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "req1", Namespace: "default"},
		Spec: cmapi.CertificateRequestSpec{
			Request:   []byte("csr-bytes"),
			IssuerRef: issuerRefFor("my-issuer"),
		},
	}
	return ar, cr
}

var req1 = ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "req1"}}

func readyCondition(cr *cmapi.CertificateRequest) *cmapi.CertificateRequestCondition {
	for i := range cr.Status.Conditions {
		if cr.Status.Conditions[i].Type == cmapi.CertificateRequestConditionReady {
			return &cr.Status.Conditions[i]
		}
	}
	return nil
}

// A conflict on the CertificateRequest write of a new request that ADCS signed at once:
// the certificate is written in the same reconcile, the condition cert-manager wrote in
// between is kept, and the CSR is sent to ADCS only once.
func TestAdcsRequestReconcile_CertificateRequestConflictIsWrittenAgainAtOnce(t *testing.T) {
	server := newAdcsBackend(t, adcsBackendConfig{
		certfnshBody:        "dummy-cert-bytes",
		certfnshContentType: "application/pkix-cert",
	})
	submissions := countSubmissions(server)
	ar, cr := newRequestPair(api.Unknown, "")
	fixture := newAdcsRequestFixture(t, server, ar, cr)
	conflictingWrites(t, fixture, &cmapi.CertificateRequest{}, 1)

	res, err := fixture.adcsRequestReconciler.Reconcile(context.Background(), req1)

	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)
	assert.Equal(t, int32(1), submissions.Load(), "the CSR must be sent to ADCS only once")

	updatedCR := &cmapi.CertificateRequest{}
	require.NoError(t, fixture.client.Get(context.Background(), req1.NamespacedName, updatedCR))
	assert.Contains(t, string(updatedCR.Status.Certificate), "dummy-cert-bytes")
	ready := readyCondition(updatedCR)
	require.NotNil(t, ready)
	assert.Equal(t, cmapi.CertificateRequestReasonIssued, ready.Reason)
	approved := false
	for _, cond := range updatedCR.Status.Conditions {
		approved = approved || cond.Type == cmapi.CertificateRequestConditionApproved
	}
	assert.True(t, approved, "the condition written by cert-manager must be kept")

	updatedAR := &api.AdcsRequest{}
	require.NoError(t, fixture.client.Get(context.Background(), req1.NamespacedName, updatedAR))
	assert.Equal(t, api.Ready, updatedAR.Status.State)
}

// A conflict on the final AdcsRequest status write: the Ready state is saved in the same
// reconcile, so the next reconcile does not send the CSR to ADCS again.
func TestAdcsRequestReconcile_AdcsRequestConflictIsWrittenAgainAtOnce(t *testing.T) {
	server := newAdcsBackend(t, adcsBackendConfig{
		certfnshBody:        "dummy-cert-bytes",
		certfnshContentType: "application/pkix-cert",
	})
	submissions := countSubmissions(server)
	ar, cr := newRequestPair(api.Unknown, "")
	fixture := newAdcsRequestFixture(t, server, ar, cr)
	conflictingWrites(t, fixture, &api.AdcsRequest{}, 1)

	res, err := fixture.adcsRequestReconciler.Reconcile(context.Background(), req1)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, res)

	updatedAR := &api.AdcsRequest{}
	require.NoError(t, fixture.client.Get(context.Background(), req1.NamespacedName, updatedAR))
	assert.Equal(t, api.Ready, updatedAR.Status.State)
	assert.Equal(t, "true", updatedAR.Annotations["example.com/touched"], "the other writer's change must be kept")

	_, err = fixture.adcsRequestReconciler.Reconcile(context.Background(), req1)
	require.NoError(t, err)
	assert.Equal(t, int32(1), submissions.Load(), "the CSR must be sent to ADCS only once")
}

// A conflict on the Pending status write: the request is checked again after
// statusCheckInterval, not after retryInterval.
func TestAdcsRequestReconcile_PendingConflictKeepsStatusCheckInterval(t *testing.T) {
	server := newAdcsBackend(t, adcsBackendConfig{
		certfnshBody: "Certificate Pending\r\n\tDisposition message: \t\tTaken Under Submission\r\n",
	})
	ar, cr := newRequestPair(api.Pending, "123")
	fixture := newAdcsRequestFixture(t, server, ar, cr)
	// The fixture uses 1s for both intervals, so make them differ.
	issuer := &api.AdcsIssuer{}
	require.NoError(t, fixture.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "my-issuer"}, issuer))
	issuer.Spec.RetryInterval = "5m"
	require.NoError(t, fixture.client.Update(context.Background(), issuer))
	conflictingWrites(t, fixture, &api.AdcsRequest{}, 1)

	res, err := fixture.adcsRequestReconciler.Reconcile(context.Background(), req1)

	require.NoError(t, err)
	assert.Equal(t, time.Second, res.RequeueAfter)

	updatedAR := &api.AdcsRequest{}
	require.NoError(t, fixture.client.Get(context.Background(), req1.NamespacedName, updatedAR))
	assert.Equal(t, api.Pending, updatedAR.Status.State)
	assert.Equal(t, "123", updatedAR.Status.Id)
}

// A conflict that does not go away: after the last attempt the request waits
// retryInterval, as before.
func TestAdcsRequestReconcile_LastingConflictWaitsRetryInterval(t *testing.T) {
	server := newAdcsBackend(t, adcsBackendConfig{
		certfnshBody:        "dummy-cert-bytes",
		certfnshContentType: "application/pkix-cert",
	})
	ar, cr := newRequestPair(api.Unknown, "")
	fixture := newAdcsRequestFixture(t, server, ar, cr)
	conflictingWrites(t, fixture, &cmapi.CertificateRequest{}, -1)

	res, err := fixture.adcsRequestReconciler.Reconcile(context.Background(), req1)

	require.NoError(t, err)
	assert.True(t, res.Requeue)
	assert.Equal(t, time.Second, res.RequeueAfter)

	updatedCR := &cmapi.CertificateRequest{}
	require.NoError(t, fixture.client.Get(context.Background(), req1.NamespacedName, updatedCR))
	assert.Empty(t, updatedCR.Status.Certificate)
}

// The conflict the interceptor produces is the one the API server returns.
func TestConflictingWritesProduceARealConflict(t *testing.T) {
	server := newAdcsBackend(t, adcsBackendConfig{})
	ar, cr := newRequestPair(api.Unknown, "")
	fixture := newAdcsRequestFixture(t, server, ar, cr)
	conflictingWrites(t, fixture, &cmapi.CertificateRequest{}, 1)

	stale := &cmapi.CertificateRequest{}
	require.NoError(t, fixture.client.Get(context.Background(), req1.NamespacedName, stale))
	err := fixture.certReconciler.Client.Status().Update(context.Background(), stale)

	assert.True(t, apierrors.IsConflict(err), "expected a conflict, got %v", err)
}
