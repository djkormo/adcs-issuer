package controllers

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	core "k8s.io/api/core/v1"
	"k8s.io/klog"

	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	cmmeta "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"

	api "github.com/djkormo/adcs-issuer/api/v1"
	"github.com/djkormo/adcs-issuer/issuers"
)

// AdcsRequestReconciler reconciles a AdcsRequest object
type AdcsRequestReconciler struct {
	client.Client
	Log                          logr.Logger
	IssuerFactory                issuers.IssuerFactory
	Recorder                     record.EventRecorder
	CertificateRequestController *CertificateRequestReconciler
}

// +kubebuilder:rbac:groups=adcs.certmanager.csf.nokia.com,resources=adcsrequests,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=adcs.certmanager.csf.nokia.com,resources=adcsrequests/status,verbs=get;update;patch

func (r *AdcsRequestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx).WithValues("adcsrequest", req.NamespacedName)

	// your logic here
	log.Info("Processing request")
	if klog.V(3) {
		klog.Infof("requesting to template: %v", r.IssuerFactory.AdcsTemplateName)
	}

	// Fetch the AdcsRequest resource being reconciled
	ar := new(api.AdcsRequest)
	if err := r.Get(ctx, req.NamespacedName, ar); err != nil {
		// We don't log error here as this is probably the 'NotFound'
		// case for deleted object.
		//
		// The Manager will log other errors.

		return ctrl.Result{}, client.IgnoreNotFound(err)

	}

	log.V(3).Info("Running request", "Processing request", req.Name)

	// The certificate of a Ready request was written to the CertificateRequest
	// on the reconcile that obtained it, before this AdcsRequest's status was
	// saved (which is what re-enqueues it). Issue() returns no certificate for
	// a Ready request, so processing it again would overwrite
	// status.certificate with nil while keeping Ready=True/Issued.
	if ar.Status.State == api.Ready {
		log.V(3).Info("Request already Ready, nothing to do")
		return ctrl.Result{}, nil
	}

	// Find the issuer
	issuer, err := r.IssuerFactory.GetIssuer(ctx, ar.Spec.IssuerRef, ar.Namespace)
	if err != nil {
		log.WithValues("issuer", ar.Spec.IssuerRef).Error(err, "Couldn't get issuer")
		return ctrl.Result{}, err
	}

	if log.V(3).Enabled() {
		log.V(3).Info("Running request", "template", issuer.AdcsTemplateName)
	}

	cert, caCert, err := issuer.Issue(ctx, ar)
	if err != nil {
		// This is a local error.
		// We don't change the request status and just put it back on the queue
		// to re-try later.
		log.Error(err, "Failed request will be re-tried", "retry interval", issuer.RetryInterval)
		return ctrl.Result{Requeue: true, RequeueAfter: issuer.RetryInterval}, nil
	}

	// Get the original CertificateRequest to set result in
	cr, err := r.CertificateRequestController.GetCertificateRequest(ctx, req.NamespacedName)
	if err != nil {
		log.Error(err, "Failed request will be re-tried", "retry interval", issuer.RetryInterval)
		return ctrl.Result{Requeue: true, RequeueAfter: issuer.RetryInterval}, nil
	}

	switch ar.Status.State {
	case api.Pending:
		// Check again later
		log.Info(fmt.Sprintf("Pending request will be re-tried in %v", issuer.StatusCheckInterval))
		err = r.saveStatus(ctx, ar)
		if err != nil {
			log.Error(err, "Failed request will be re-tried", "retry interval", issuer.RetryInterval)
			return ctrl.Result{Requeue: true, RequeueAfter: issuer.RetryInterval}, nil
		}
		return ctrl.Result{Requeue: true, RequeueAfter: issuer.StatusCheckInterval}, nil
	case api.Ready:

		// ADCS can answer 200 application/pkix-cert with an empty body. Never
		// mark the CertificateRequest Issued without a certificate (the CA chain
		// alone would otherwise be written as the certificate). The AdcsRequest
		// status is not saved either, so the request is retried.
		if len(cert) == 0 {
			log.Error(fmt.Errorf("empty certificate"), "ADCS returned Ready without a certificate, will be re-tried", "retry interval", issuer.RetryInterval)
			return ctrl.Result{Requeue: true, RequeueAfter: issuer.RetryInterval}, nil
		}

		// Combine the certificates, as we need the intermediate certs in with the CA.
		combinedCert := cert
		if caCert != nil {
			combinedCert = append(cert, caCert...)
		}

		if log.V(5).Enabled() {
			s := string(cert)
			log.V(5).Info("certificate obtained", "certificate", s)
		}

		// CA cert is inside the cert above
		// cr.Status.CA = caCert
		err = r.setCertificateRequestStatus(ctx, &cr, combinedCert, cmmeta.ConditionTrue, cmapi.CertificateRequestReasonIssued, "ADCS request successful")
		if err != nil {
			log.Error(err, "Failed request will be re-tried", "retry interval", issuer.RetryInterval)
			return ctrl.Result{Requeue: true, RequeueAfter: issuer.RetryInterval}, nil
		}

	case api.Rejected:
		// This is a little hack for strange cert-manager behavior in case of failed request. Cert-manager automatically
		// re-tries such requests (re-created CertificateRequest object) what doesn't make sense in case of rejection.
		// We keep the Reason 'Pending' to prevent from re-trying while the actual status is in the Status Condition's Message field.
		// TODO: change it when cert-manager handles this better.
		err = r.setCertificateRequestStatus(ctx, &cr, nil, cmmeta.ConditionFalse, cmapi.CertificateRequestReasonPending, "ADCS request rejected")
		if err != nil {
			log.Error(err, "Failed request will be re-tried", "retry interval", issuer.RetryInterval)
			return ctrl.Result{Requeue: true, RequeueAfter: issuer.RetryInterval}, nil
		}

	case api.Errored:
		err = r.setCertificateRequestStatus(ctx, &cr, nil, cmmeta.ConditionFalse, cmapi.CertificateRequestReasonFailed, "ADCS request errored")
		if err != nil {
			log.Error(err, "Failed request will be re-tried", "retry interval", issuer.RetryInterval)
			return ctrl.Result{Requeue: true, RequeueAfter: issuer.RetryInterval}, nil
		}
	}

	err = r.saveStatus(ctx, ar)
	if err != nil {
		log.Error(err, "Failed request will be re-tried", "retry interval", issuer.RetryInterval)
		return ctrl.Result{Requeue: true, RequeueAfter: issuer.RetryInterval}, nil
	}

	return ctrl.Result{}, nil
}

// A status write fails with a conflict ("the object has been modified") when another
// writer, usually cert-manager, changed the object after this reconcile read it. Nothing
// is wrong with the request, so the object is read again and the write is repeated at
// once. retry.DefaultBackoff (four attempts, about 10ms, 50ms and 250ms apart) gives the
// client's cache time to catch up with the other writer's change.
//
// Before, every conflict waited retryInterval (5m by default). A certificate that ADCS had
// already signed then reached its CertificateRequest minutes late. Worse, when the
// CertificateRequest write of a new request conflicted, the AdcsRequest status was never
// saved, and the next reconcile sent the CSR to ADCS again. Repeating the write in the
// same reconcile keeps the signed certificate.
//
// Other errors, and conflicts that remain after the last attempt, are returned to the
// caller, which waits retryInterval as before.

// saveStatus writes the status of ar. On a conflict it reads ar again, puts the new
// status back and writes again.
func (r *AdcsRequestReconciler) saveStatus(ctx context.Context, ar *api.AdcsRequest) error {
	status := *ar.Status.DeepCopy()
	first := true
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if !first {
			if err := r.Get(ctx, client.ObjectKeyFromObject(ar), ar); err != nil {
				return err
			}
			ar.Status = status
		}
		first = false
		return r.setStatus(ctx, ar)
	})
}

// setCertificateRequestStatus sets the Ready condition of cr and, if certificate is not
// nil, its certificate. On a conflict it reads cr again and sets both again, so the
// conditions that cert-manager wrote in between are kept.
func (r *AdcsRequestReconciler) setCertificateRequestStatus(ctx context.Context, cr *cmapi.CertificateRequest, certificate []byte, status cmmeta.ConditionStatus, reason, message string) error {
	first := true
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if !first {
			if err := r.Get(ctx, client.ObjectKeyFromObject(cr), cr); err != nil {
				return err
			}
		}
		first = false
		if certificate != nil {
			cr.Status.Certificate = certificate
		}
		return r.CertificateRequestController.SetStatus(ctx, cr, status, reason, "%s", message)
	})
}

func (r *AdcsRequestReconciler) setStatus(ctx context.Context, ar *api.AdcsRequest) error {

	// Fire an Event to additionally inform users of the change
	eventType := core.EventTypeNormal
	if ar.Status.State == api.Errored || ar.Status.State == api.Rejected {
		eventType = core.EventTypeWarning
	}
	r.Recorder.Event(ar, eventType, string(ar.Status.State), ar.Status.Reason)

	return r.Status().Update(ctx, ar)
}

func (r *AdcsRequestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&api.AdcsRequest{}).
		Complete(r)
}
