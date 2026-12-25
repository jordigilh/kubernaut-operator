/*
Copyright 2026 Jordi Gil.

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
	"bytes"
	"context"
	cryptotls "crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	monitoringv1alpha1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1alpha1"
	"golang.org/x/time/rate"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	sigsyaml "sigs.k8s.io/yaml"

	kubernautv1alpha2 "github.com/jordigilh/kubernaut-operator/api/v1alpha2"
	"github.com/jordigilh/kubernaut-operator/internal/policy"
	"github.com/jordigilh/kubernaut-operator/internal/resources"
)

// Requeue intervals for different reconciliation states.
const (
	requeueMigrationPoll         = 10 * time.Second
	requeueDegraded              = 15 * time.Second
	requeueError                 = 30 * time.Second
	requeueRunning               = 60 * time.Second
	certManagerIssuerKind        = "Issuer"
	certManagerClusterIssuerKind = "ClusterIssuer"
)

// Condition reasons used in status patches.
const (
	ReasonSecretsValid                   = "SecretsValid"
	ReasonPrecreatedConfigurationInvalid = "PrecreatedConfigurationInvalid"
	ReasonCRDsReady                      = "CRDsReady"
	ReasonMigrationComplete              = "MigrationComplete"
	ReasonMigrationFailed                = "MigrationFailed"
	ReasonMigrationInProgress            = "MigrationInProgress"
	ReasonRBACReady                      = "RBACReady"
	ReasonWebhooksReady                  = "WebhooksReady"
	ReasonManifestsApplied               = "ManifestsApplied"
	ReasonPlatformCapabilitiesReady      = "CapabilitiesDiscovered"
	ReasonTLSReady                       = "TLSReady"
	ReasonTLSNotReady                    = "TLSNotReady"
	ReasonTLSWebhookCABundleBootstrapped = "TLSWebhookCABundleBootstrapped"
	ReasonTLSWaitingForServiceCA         = "WaitingForServiceCA"
	ReasonFleetTrustSecretInvalid        = "FleetTrustSecretInvalid"
	ReasonFleetACMSourceSecretInvalid    = "FleetACMSourceSecretInvalid" //nolint:gosec // status reason constant, not credential data
	ReasonMonitoringTLSNotReady          = "MonitoringTLSNotReady"
	ReasonTelemetrySecretInvalid         = "TelemetrySecretInvalid"
	ReasonTelemetryAmbientInvalid        = "TelemetryAmbientTrustInvalid"
	ReasonAuditHashKeyInvalid            = "AuditHashKeyInvalid"
	ReasonExposureInternal               = "InternalOnly"
	ReasonMonitoringAvailable            = "MonitoringAvailable"
	ReasonMonitoringDisabled             = "MonitoringDisabled"
	ReasonMonitoringUnavailable          = "MonitoringUnavailable"

	ReasonAnsibleDisabled        = "Disabled"
	ReasonAnsibleReady           = "Ready"
	ReasonAnsibleTokenNotFound   = "TokenSecretNotFound"
	ReasonAnsibleTokenKeyMissing = "TokenKeyMissing"

	ReasonRBACApplyFailed            = "RBACApplyFailed"
	ReasonAdditionalRBACFullyBound   = "FullyBound"
	ReasonAdditionalRBACPartialBound = "PartiallyBound"

	ReasonAlertManagerAuthReady           = "Ready"
	ReasonAlertManagerAuthNotConfigured   = "SecretNameNotConfigured"
	ReasonAlertManagerAuthSecretMissing   = "TokenSecretNotFound"
	ReasonAlertManagerAuthKeyMissing      = "TokenKeyMissing"
	ReasonAlertManagerAuthGatewayDisabled = "GatewayDisabled"
	ReasonAlertManagerAuthDisabled        = "Disabled"
)

const (
	monitoringTLSDefaultCAKey = "ca.crt"
)

// KubernautReconciler reconciles a Kubernaut object.
type KubernautReconciler struct {
	client.Client
	Scheme                      *runtime.Scheme
	Recorder                    events.EventRecorder
	RestCfg                     *rest.Config
	APIReader                   client.Reader
	now                         func() time.Time
	ensureTLSConfigMapsOverride func(context.Context, *kubernautv1alpha2.Kubernaut, resources.TLSMaterial, []byte) error
}

var newGeneratedAuditHashKeySecret = resources.NewDataStorageAuditHashKeySecret
var dataStorageAuditHashKeyFingerprint = resources.DataStorageAuditHashKeyFingerprint

// +kubebuilder:rbac:groups=kubernaut.ai,resources=kubernauts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kubernaut.ai,resources=kubernauts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kubernaut.ai,resources=kubernauts/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services;configmaps;secrets;serviceaccounts;namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=endpoints,resourceNames=kubernetes,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,resourceNames=default-ingress-cert,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;clusterrolebindings;roles;rolebindings,verbs=get;list;watch;create;update;patch;delete;escalate;bind
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// Standard NetworkPolicy is the only runtime policy API managed by the operator.
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations;validatingwebhookconfigurations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;create;update;patch
// CertManager mode reads an administrator-selected Issuer or ClusterIssuer.
// When CR-configured provisioning is enabled, the operator also creates and
// updates its namespaced Issuer/Certificate resources; cert-manager owns the
// generated output Secrets.
// +kubebuilder:rbac:groups=cert-manager.io,resources=issuers,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=cert-manager.io,resources=clusterissuers,verbs=get;list;watch
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=config.openshift.io,resources=apiservers;ingresses;networks;clusterversions,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors;prometheusrules;alertmanagerconfigs,verbs=get;list;watch;create;update;patch;delete
// Reconcile is the main reconciliation loop for the Kubernaut singleton CR.
//
// The blank line and this doc comment above are required, not stylistic: Go
// attaches an unbroken comment block directly above a func as that func's
// GoDoc, and controller-gen's marker-association logic only treats markers
// as package-level (which +kubebuilder:rbac markers must be) for specific
// node kinds (GenDecl/TypeSpec/Field/File) or "floating" comments -- a
// FuncDecl's GoDoc isn't one of them, so a marker block glued directly to
// this function's declaration is silently dropped by `make manifests`
// (verified: 0 RBAC rules generated without this separation, 231 with it).
func (r *KubernautReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	kn := &kubernautv1alpha2.Kubernaut{}
	if err := r.Get(ctx, req.NamespacedName, kn); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if kn.Name != kubernautv1alpha2.SingletonName {
		log.Info("ignoring CR with unexpected name", "name", kn.Name, "expected", kubernautv1alpha2.SingletonName)
		return ctrl.Result{}, nil
	}
	// Child-resource loggers use name/namespace for the child, including empty
	// namespaces on cluster-scoped objects. Keep the CR identity unambiguous.
	ctx = logf.IntoContext(ctx, log.WithValues("kubernautName", kn.Name, "kubernautNamespace", kn.Namespace,
		"kubernautUID", kn.UID, "generation", kn.Generation, "resourceVersion", kn.ResourceVersion))

	if !kn.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, kn, kn)
	}
	// Preserve the existing cluster-wide contract even if concurrent CREATEs
	// bypass admission's pre-persistence check. See PR-515-AUDIT-REMEDIATION.md.
	if err := r.authorizeSingleton(ctx, kn); err != nil {
		log.Error(err, "cluster-wide singleton activation blocked", "namespace", kn.Namespace,
			"name", kn.Name, "generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		return ctrl.Result{}, err
	}

	if !controllerutil.ContainsFinalizer(kn, kubernautv1alpha2.FinalizerName) {
		controllerutil.AddFinalizer(kn, kubernautv1alpha2.FinalizerName)
		return ctrl.Result{}, r.Update(ctx, kn)
	}

	return r.reconcilePhases(ctx, kn, kn)
}

// authorizeSingleton uses persisted cluster-wide state, not an admission-time
// check or a potentially stale manager cache. The existing finalizer keeps the
// authorized instance present through ordinary deletion/cleanup.
func (r *KubernautReconciler) authorizeSingleton(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	reader := r.APIReader
	if reader == nil {
		// Directly constructed test reconcilers use an uncached API or fake client;
		// SetupWithManager always provides the production uncached APIReader.
		reader = r.Client
	}
	instances := &kubernautv1alpha2.KubernautList{}
	if err := reader.List(ctx, instances); err != nil {
		return fmt.Errorf("checking cluster-wide singleton: %w", err)
	}
	if len(instances.Items) != 1 {
		return fmt.Errorf("cluster-wide singleton conflict: found %d Kubernaut CRs; remove competing objects before retrying", len(instances.Items))
	}
	sole := &instances.Items[0]
	if client.ObjectKeyFromObject(sole) != client.ObjectKeyFromObject(kn) || sole.UID != kn.UID || !sole.DeletionTimestamp.IsZero() {
		return fmt.Errorf("cluster-wide singleton is absent, replaced or terminating; activation denied")
	}
	return nil
}

func (r *KubernautReconciler) reconcilePhases(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	log.Info("reconciling phases", "currentPhase", kn.Status.Phase)
	// Validate startup inputs before policy reconciliation so
	// invalid CRs publish their precise validation condition. Validation creates
	// no migration Job or workload; native isolation is still required before
	// migration and service-workload activation below.
	result, err := r.phaseValidate(ctx, kn, knV2)
	if err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(kn), kn); err != nil {
		return ctrl.Result{}, err
	}

	// Required isolation must exist before a migration Job or service workload
	// can start. Failure never prunes the last known-good standard policy.
	if err := r.reconcileNetworkPolicies(ctx, kn, knV2); err != nil {
		log.Error(err, "native isolation blocks active reconciliation")
		return ctrl.Result{}, err
	}

	result, err = r.phaseMigrate(ctx, kn)
	if err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(kn), kn); err != nil {
		return ctrl.Result{}, err
	}

	// Always run phaseDeploy — the spec-hash check inside ensureResource
	// short-circuits API writes when no drift is detected, making this cheap.
	if err := r.phaseDeploy(ctx, kn, knV2); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(kn), kn); err != nil {
		return ctrl.Result{}, err
	}

	return r.phaseRunning(ctx, kn, knV2)
}

// ---------- Phase: Validate ----------

func (r *KubernautReconciler) validateDatabaseInputs(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) (ctrl.Result, error, bool) {
	checks := []struct {
		validation func() error
		reason     string
		message    string
	}{
		{
			validation: func() error { return r.ensureDataStorageAuditHashKey(ctx, kn) },
			reason:     ReasonAuditHashKeyInvalid,
			message:    "DataStorage audit HMAC key validation failed",
		},
		{
			validation: func() error { return resources.ValidateHostname(kn.Spec.PostgreSQL.Host) },
			reason:     "PostgreSQLHostInvalid",
			message:    "PostgreSQL host validation failed",
		},
		{
			validation: func() error { return resources.ValidateHostname(kn.Spec.Valkey.Host) },
			reason:     "ValkeyHostInvalid",
			message:    "Valkey host validation failed",
		},
		{
			validation: func() error {
				return r.validatePostgreSQLSecret(ctx, kn)
			},
			reason:  "PostgreSQLSecretInvalid",
			message: "PostgreSQL secret validation failed",
		},
		{
			validation: func() error {
				return r.validateValkeySecret(ctx, kn)
			},
			reason:  "ValkeySecretInvalid",
			message: "Valkey secret validation failed",
		},
	}
	for _, check := range checks {
		if err := check.validation(); err != nil {
			logf.FromContext(ctx).Error(err, check.message,
				"namespace", kn.Namespace, "name", kn.Name,
				"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
			if r.Recorder != nil {
				r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, check.reason, "Validate", "%s: %v", check.message, err)
			}
			result, statusErr := r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
				check.reason, fmt.Sprintf("%s: %v", check.message, err))
			return result, statusErr, true
		}
	}
	return ctrl.Result{}, nil, false
}

// validatePostgreSQLSecret reads and validates the administrator-owned
// PostgreSQL Secret referenced by the Kubernaut CR.
func (r *KubernautReconciler) validatePostgreSQLSecret(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: kn.Spec.PostgreSQL.SecretName}, secret); err != nil {
		return fmt.Errorf("reading PostgreSQL secret %q: %w", kn.Spec.PostgreSQL.SecretName, err)
	}
	return resources.ValidatePostgreSQLSecret(secret)
}

// validateValkeySecret reads and validates the administrator-owned Valkey
// Secret referenced by the Kubernaut CR without mutating it.
func (r *KubernautReconciler) validateValkeySecret(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: kn.Spec.Valkey.SecretName}, secret); err != nil {
		return fmt.Errorf("reading Valkey secret %q: %w", kn.Spec.Valkey.SecretName, err)
	}
	return resources.ValidateValkeySecret(secret)
}

//nolint:funlen // validation order is intentionally explicit and phase-gated.
func (r *KubernautReconciler) phaseValidate(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if result, err, handled := r.validateDatabaseInputs(ctx, kn); handled {
		return result, err
	}

	validationErrs := resources.ValidateKubernaut(kn)
	validationErrs = append(validationErrs, resources.ValidateFleet(knV2)...)
	if len(validationErrs) > 0 {
		return r.handleSpecValidationFailure(ctx, kn, validationErrs)
	}

	if result, err, handled := r.validatePrecreatedConfigurationPhase(ctx, kn, knV2); handled {
		return result, err
	}

	if result, err, handled := r.validateTelemetryMaterial(ctx, kn, knV2); handled {
		return result, err
	}

	if err := r.validateFleetTrustSecrets(ctx, knV2); err != nil {
		log.Error(err, "Fleet trust Secret validation failed",
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		return r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
			ReasonFleetTrustSecretInvalid, fmt.Sprintf("Fleet trust material validation failed: %v", err))
	}
	if err := r.validateFleetMetadataCacheACMSourceSecrets(ctx, knV2); err != nil {
		log.Error(err, "FMC ACM source Secret validation failed",
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		return r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
			ReasonFleetACMSourceSecretInvalid, fmt.Sprintf("FMC ACM source Secret validation failed: %v", err))
	}
	if err := r.validateMonitoringTLS(ctx, knV2); err != nil {
		log.Error(err, "Monitoring TLS trust source validation failed",
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		return r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
			ReasonMonitoringTLSNotReady, fmt.Sprintf("monitoring TLS trust validation failed: %v", err))
	}

	tlsMaterial, err := r.validateTLSConfiguration(ctx, kn)
	if err != nil {
		return r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionTLSReady,
			ReasonTLSNotReady, err.Error())
	}
	if result, err, handled := r.validateTelemetryTrust(ctx, kn); handled {
		return result, err
	}
	tlsMode := string(kn.Spec.TLS.Mode)
	if tlsMode == "" {
		tlsMode = string(kubernautv1alpha2.TLSModeServiceCA)
	}
	log.Info("BYO and runtime TLS sources validated",
		"generation", kn.Generation,
		"resourceVersion", kn.ResourceVersion,
		"tlsMode", tlsMode,
		"tlsSource", tlsMaterial.Source)
	return ctrl.Result{}, r.patchStatus(ctx, kn, func() {
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type: kubernautv1alpha2.ConditionBYOValidated, Status: metav1.ConditionTrue,
			Reason: ReasonSecretsValid, Message: "pre-created startup configuration and database/cache inputs are valid",
			ObservedGeneration: kn.Generation,
		})
		platformMessage := "generic Kubernetes capabilities detected; optional OpenShift and monitoring APIs are not required"
		if tlsMaterial.Source == resources.TLSMaterialSourceServiceCA {
			platformMessage = "OpenShift capabilities detected; optional platform adapters are enabled"
		}
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type:               kubernautv1alpha2.ConditionPlatformCapabilitiesReady,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonPlatformCapabilitiesReady,
			Message:            platformMessage,
			ObservedGeneration: kn.Generation,
		})
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type:               kubernautv1alpha2.ConditionTLSReady,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonTLSReady,
			Message:            fmt.Sprintf("runtime TLS mode %s is configured", tlsMode),
			ObservedGeneration: kn.Generation,
		})
		r.setPhase(kn, kubernautv1alpha2.PhaseValidating)
	})
}

func (r *KubernautReconciler) validatePrecreatedConfigurationPhase(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	knV2 *kubernautv1alpha2.Kubernaut,
) (ctrl.Result, error, bool) {
	if err := r.validatePrecreatedConfiguration(ctx, kn, knV2); err != nil {
		logf.FromContext(ctx).Error(err, "pre-created configuration validation failed",
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		if r.Recorder != nil {
			r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, ReasonPrecreatedConfigurationInvalid,
				"Reconcile", "%v", err)
		}
		result, statusErr := r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
			ReasonPrecreatedConfigurationInvalid, err.Error())
		return result, statusErr, true
	}
	return ctrl.Result{}, nil, false
}

func (r *KubernautReconciler) handleSpecValidationFailure(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, validationErrs []error) (ctrl.Result, error) {
	msgs := make([]string, len(validationErrs))
	for i, validationErr := range validationErrs {
		msgs[i] = validationErr.Error()
	}
	validationErr := fmt.Errorf("CR validation failed: %s", strings.Join(msgs, "; "))
	logf.FromContext(ctx).Error(validationErr, "Kubernaut specification validation failed",
		"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
	if r.Recorder != nil {
		r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, "SpecValidationFailed", "Validate", "%v", validationErr)
	}
	return r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
		"SpecValidationFailed", validationErr.Error())
}

func (r *KubernautReconciler) validateTelemetryTrust(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
) (ctrl.Result, error, bool) {
	if err := r.ensureTelemetryAmbientTrustSource(ctx, kn); err != nil {
		logf.FromContext(ctx).Error(err, "Ambient telemetry trust source could not be prepared",
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		result, statusErr := r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
			ReasonTelemetryAmbientInvalid, fmt.Sprintf("ambient telemetry trust preparation failed: %v", err))
		return result, statusErr, true
	}
	if err := r.validateTelemetryAmbientTrust(ctx, kn); err != nil {
		if errors.Is(err, errTelemetryAmbientTrustPending) {
			logf.FromContext(ctx).Info("ambient telemetry trust is not ready; waiting before deployment",
				"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
			result, statusErr := r.setTelemetryAmbientTrustPending(ctx, kn, err)
			return result, statusErr, true
		}
		logf.FromContext(ctx).Error(err, "Ambient telemetry trust validation failed",
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		result, statusErr := r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
			ReasonTelemetryAmbientInvalid, fmt.Sprintf("ambient telemetry trust validation failed: %v", err))
		return result, statusErr, true
	}
	return ctrl.Result{}, nil, false
}

func (r *KubernautReconciler) validateTelemetryMaterial(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	knV2 *kubernautv1alpha2.Kubernaut,
) (ctrl.Result, error, bool) {
	if err := r.validateTelemetrySecrets(ctx, knV2); err != nil {
		logf.FromContext(ctx).Error(err, "Telemetry Secret validation failed",
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		result, statusErr := r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionBYOValidated,
			ReasonTelemetrySecretInvalid, fmt.Sprintf("telemetry material validation failed: %v", err))
		return result, statusErr, true
	}
	return ctrl.Result{}, nil, false
}

// ---------- Phase: Migrate ----------

func (r *KubernautReconciler) phaseMigrate(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) (ctrl.Result, error) {
	if err := r.ensureMigrationPrereqs(ctx, kn); err != nil {
		if errors.Is(err, resources.ErrOwnershipConflict) {
			r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, "OwnershipConflict", "Reconcile", "%v", err)
		}
		return r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionCRDsInstalled,
			"CRDInstallFailed", err.Error())
	}

	result, err := r.ensureMigrationJob(ctx, kn)
	if err != nil || result.RequeueAfter > 0 {
		return result, err
	}

	log := logf.FromContext(ctx)
	log.Info("database migration completed")
	r.Recorder.Eventf(kn, nil, corev1.EventTypeNormal, ReasonMigrationComplete, "Reconcile", "Database migration job succeeded")
	return ctrl.Result{}, r.patchStatus(ctx, kn, func() {
		r.setPhase(kn, kubernautv1alpha2.PhaseDeploying)
		setCRDsReady(kn)
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type: kubernautv1alpha2.ConditionMigrationComplete, Status: metav1.ConditionTrue,
			Reason: ReasonMigrationComplete, Message: "Database migration job succeeded",
			ObservedGeneration: kn.Generation,
		})
	})
}

// ensureMigrationPrereqs installs CRDs and ensures the migration ConfigMap.
func (r *KubernautReconciler) ensureMigrationPrereqs(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	if err := resources.EnsureCRDs(ctx, r.RestCfg); err != nil {
		return err
	}

	tlsMaterial, tlsBundle, err := r.ensureRuntimeTLS(ctx, kn)
	if err != nil {
		return fmt.Errorf("ensuring runtime TLS before migration: %w", err)
	}
	if err := r.ensureTLSConfigMapsForMaterial(ctx, kn, tlsMaterial, tlsBundle); err != nil {
		return fmt.Errorf("ensuring generic TLS trust before migration: %w", err)
	}

	migrationCM, err := resources.MigrationConfigMap(kn)
	if err != nil {
		return fmt.Errorf("building migration configmap: %w", err)
	}
	if err := r.ensureNamespaced(ctx, kn, migrationCM); err != nil {
		return fmt.Errorf("ensuring migration configmap: %w", err)
	}

	if tlsMaterial.Source == resources.TLSMaterialSourceServiceCA {
		caCM := resources.InterServiceCAConfigMap(kn)
		if err := r.ensureNamespaced(ctx, kn, caCM); err != nil {
			return fmt.Errorf("ensuring inter-service-ca configmap: %w", err)
		}
		trustBundleCM := resources.TrustBundleConfigMap(kn)
		if err := r.ensureNamespaced(ctx, kn, trustBundleCM); err != nil {
			return fmt.Errorf("ensuring inter-service-trust-bundle configmap: %w", err)
		}
	}
	return nil
}

// ensureMigrationJob creates the migration Job if absent, then checks its
// status. Returns a zero Result when the job has completed successfully;
// returns a non-zero Result (requeue) when the job is still running or failed.
//
// A live, authorized Job with a matching migration status hash is considered
// up-to-date and short-circuits the migration phase, avoiding unnecessary pod
// churn on operator restarts. Authorization must precede this shortcut.
func (r *KubernautReconciler) ensureMigrationJob(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	migrationJob, err := resources.MigrationJob(kn)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("building migration job: %w", err)
	}
	credentialRevision, err := r.postgresqlCredentialRevision(ctx, kn)
	if err != nil {
		return ctrl.Result{}, err
	}
	if migrationJob.Annotations == nil {
		migrationJob.Annotations = make(map[string]string, 1)
	}
	migrationJob.Annotations[resources.AnnotationPostgreSQLCredentialRevision] = credentialRevision
	desiredHash := resources.SpecHash(migrationJob)
	setHashAnnotation(migrationJob, desiredHash)

	existingJob := &batchv1.Job{}
	created, err := r.createIfNotFound(ctx, kn, migrationJob, existingJob)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring migration job: %w", err)
	}
	if created {
		existingJob = migrationJob
	}
	for _, cond := range existingJob.Status.Conditions {
		if cond.Type == batchv1.JobComplete && cond.Status == corev1.ConditionTrue {
			return r.handleCompleteMigrationJob(ctx, kn, existingJob, desiredHash)
		}
		if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue {
			return r.handleFailedMigrationJob(ctx, kn, existingJob, credentialRevision)
		}
	}
	// The status hash is only a no-op shortcut after terminal Job handling. A
	// previously successful hash must not hide a failed Job from a newly
	// corrected dependency revision.
	if kn.Status.LastMigrationHash == desiredHash {
		return ctrl.Result{}, nil
	}

	log.Info("waiting for migration job to complete")
	if err := r.patchStatus(ctx, kn, func() {
		r.setPhase(kn, kubernautv1alpha2.PhaseMigrating)
		setCRDsReady(kn)
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type: kubernautv1alpha2.ConditionMigrationComplete, Status: metav1.ConditionFalse,
			Reason: ReasonMigrationInProgress, Message: "Database migration job is running",
			ObservedGeneration: kn.Generation,
		})
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueMigrationPoll}, nil
}

// handleCompleteMigrationJob processes a migration Job that has reached
// JobComplete. If its spec-hash annotation still matches the desired hash,
// migration status is recorded as done; otherwise the stale job is deleted
// so a fresh one gets created on the next reconcile.
func (r *KubernautReconciler) handleCompleteMigrationJob(
	ctx context.Context, kn *kubernautv1alpha2.Kubernaut, existingJob *batchv1.Job, desiredHash string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if existingJob.GetAnnotations()[resources.AnnotationSpecHash] == desiredHash {
		now := metav1.Now()
		return ctrl.Result{}, r.patchStatus(ctx, kn, func() {
			kn.Status.LastMigrationHash = desiredHash
			kn.Status.LastMigrationTime = &now
		})
	}

	log.Info("completed migration job has stale spec-hash, deleting for re-run")
	propagation := metav1.DeletePropagationBackground
	if err := r.deleteObservedResource(ctx, existingJob, &client.DeleteOptions{
		PropagationPolicy: &propagation,
	}); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("deleting stale migration job: %w", err)
	}
	return ctrl.Result{RequeueAfter: time.Millisecond}, nil
}

// handleFailedMigrationJob processes a migration Job that has reached
// JobFailed. The failed Job is retained for the current dependency revision;
// only a stale revision is deleted for a fresh attempt.
func (r *KubernautReconciler) handleFailedMigrationJob(
	ctx context.Context, kn *kubernautv1alpha2.Kubernaut, existingJob *batchv1.Job, credentialRevision string,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if existingJob.GetAnnotations()[resources.AnnotationPostgreSQLCredentialRevision] != credentialRevision {
		log.Info("failed migration job has stale PostgreSQL credential revision, deleting for re-run")
		propagation := metav1.DeletePropagationBackground
		if err := r.deleteObservedResource(ctx, existingJob, &client.DeleteOptions{
			PropagationPolicy: &propagation,
		}); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("deleting stale failed migration job: %w", err)
		}
		return ctrl.Result{RequeueAfter: time.Millisecond}, nil
	}

	failureMessage := "migration job reached a terminal failed state"
	for _, condition := range existingJob.Status.Conditions {
		if condition.Type == batchv1.JobFailed && (condition.Reason != "" || condition.Message != "") {
			failureMessage = strings.TrimSpace(strings.Join([]string{condition.Reason, condition.Message}, ": "))
			break
		}
	}
	log.Info("migration job failed; retaining for manual dependency correction", "failed", existingJob.Status.Failed)
	if r.Recorder != nil {
		r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, ReasonMigrationFailed, "Reconcile", "%s", failureMessage)
	}
	return r.setConditionAndRequeue(ctx, kn, kubernautv1alpha2.ConditionMigrationComplete,
		ReasonMigrationFailed, fmt.Sprintf("Database migration failed: %s; correct the referenced PostgreSQL dependency and update its Secret before retrying", failureMessage))
}

// setCRDsReady sets the ConditionCRDsInstalled condition to True on the
// in-memory Kubernaut object. Call within a patchStatus mutation closure.
func setCRDsReady(kn *kubernautv1alpha2.Kubernaut) {
	meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
		Type: kubernautv1alpha2.ConditionCRDsInstalled, Status: metav1.ConditionTrue,
		Reason: ReasonCRDsReady, Message: "All workload CRDs installed",
		ObservedGeneration: kn.Generation,
	})
}

// ---------- Phase: Deploy ----------

//nolint:gocyclo // this phase is an ordered lifecycle transaction; each step must stop deployment on failure.
func (r *KubernautReconciler) phaseDeploy(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	if kn.Spec.APIFrontendEnabled() || kn.Spec.ConsoleEnabled() {
		logf.FromContext(ctx).Info("resolved shared OIDC issuer",
			"issuerURL", kn.Spec.EffectiveIssuerURL(),
			"source", kn.Spec.EffectiveIssuerSource(),
			"generation", kn.Generation,
			"resourceVersion", kn.ResourceVersion,
		)
	}
	if err := r.deployWorkflowNamespace(ctx, kn); err != nil {
		return err
	}
	if err := r.deployServiceAccounts(ctx, kn); err != nil {
		return err
	}
	if err := r.deployRBAC(ctx, kn, knV2); err != nil {
		return r.handleRBACDeployError(ctx, kn, err)
	}

	pgSecret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: kn.Spec.PostgreSQL.SecretName}, pgSecret); err != nil {
		return fmt.Errorf("fetching pg secret for config: %w", err)
	}
	dbName := string(pgSecret.Data["POSTGRES_DB"])
	dbUser := string(pgSecret.Data["POSTGRES_USER"])

	tlsProfile := r.resolveClusterTLSProfile(ctx)

	tlsMaterial, tlsBundle, err := r.ensureRuntimeTLS(ctx, kn)
	if err != nil {
		if statusErr := r.patchStatus(ctx, kn, func() {
			meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
				Type:               kubernautv1alpha2.ConditionTLSReady,
				Status:             metav1.ConditionFalse,
				Reason:             ReasonTLSNotReady,
				Message:            err.Error(),
				ObservedGeneration: kn.Generation,
			})
		}); statusErr != nil {
			logf.FromContext(ctx).Error(statusErr, "failed to patch runtime TLS status")
		}
		return fmt.Errorf("ensuring runtime TLS: %w", err)
	}

	runtimeKnV2 := r.monitoringConfigView(ctx, knV2)
	cmHashes, err := r.deployConfigMaps(ctx, kn, runtimeKnV2, dbName, dbUser, tlsProfile)
	if err != nil {
		return err
	}
	if err := r.ensureTLSConfigMapsForMaterial(ctx, kn, tlsMaterial, tlsBundle); err != nil {
		return err
	}
	telemetryRevisions, err := r.telemetryMaterialRevisions(ctx, knV2)
	if err != nil {
		return fmt.Errorf("resolving telemetry material revision: %w", err)
	}
	fleetMCPGatewayRevision, err := r.fleetMCPGatewayTrustRevision(ctx, knV2)
	if err != nil {
		return fmt.Errorf("resolving fleet MCP Gateway trust revision: %w", err)
	}
	telemetryRevisions.FleetMCPGateway = fleetMCPGatewayRevision
	signingRevision, err := r.dataStorageSigningMaterialRevision(ctx, kn)
	if err != nil {
		return fmt.Errorf("resolving DataStorage signing material revision: %w", err)
	}
	telemetryRevisions.DataStorageSigning = signingRevision
	dependencyRevision, err := r.dataStorageDependencyRevision(ctx, kn)
	if err != nil {
		return fmt.Errorf("resolving DataStorage dependency revision: %w", err)
	}
	telemetryRevisions.DataStorageDependency = dependencyRevision
	if err := r.deployAdmissionWebhooks(ctx, kn, tlsMaterial, tlsBundle); err != nil {
		return err
	}
	if err := r.deployWorkloads(ctx, kn, runtimeKnV2, cmHashes, telemetryRevisions); err != nil {
		return err
	}

	r.Recorder.Eventf(kn, nil, corev1.EventTypeNormal, ReasonManifestsApplied, "Reconcile", "All service manifests applied")
	return r.finalizeDeployStatus(ctx, kn)
}

// handleRBACDeployError records a failed-RBAC status condition and a
// warning event, then returns the original error for the caller to
// propagate. Extracted from phaseDeploy to keep its cyclomatic complexity
// within threshold.
func (r *KubernautReconciler) handleRBACDeployError(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, err error) error {
	if statusErr := r.patchStatus(ctx, kn, func() {
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type: kubernautv1alpha2.ConditionRBACProvisioned, Status: metav1.ConditionFalse,
			Reason: ReasonRBACApplyFailed, Message: err.Error(),
			ObservedGeneration: kn.Generation,
		})
	}); statusErr != nil {
		logf.FromContext(ctx).Error(statusErr, "failed to patch RBAC status condition")
	}
	r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, ReasonRBACApplyFailed, "Reconcile",
		"Failed to provision RBAC: %v", err)
	return err
}

// finalizeDeployStatus records the terminal Deploying-phase status
// conditions (RBAC, webhooks, internal exposure, services) once all deploy sub-steps
// have succeeded. Extracted from phaseDeploy to keep its cyclomatic
// complexity within threshold.
func (r *KubernautReconciler) finalizeDeployStatus(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	return r.patchStatus(ctx, kn, func() {
		r.setPhase(kn, kubernautv1alpha2.PhaseDeploying)
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type: kubernautv1alpha2.ConditionRBACProvisioned, Status: metav1.ConditionTrue,
			Reason: ReasonRBACReady, Message: "All RBAC resources provisioned",
			ObservedGeneration: kn.Generation,
		})
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type: kubernautv1alpha2.ConditionWebhooksConfigured, Status: metav1.ConditionTrue,
			Reason: ReasonWebhooksReady, Message: "Admission webhooks configured",
			ObservedGeneration: kn.Generation,
		})
		exposureCondition := metav1.Condition{
			Type:               kubernautv1alpha2.ConditionExposureReady,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonExposureInternal,
			Message:            "external exposure is administrator-owned; operator-managed Services remain internal",
			ObservedGeneration: kn.Generation,
		}
		meta.SetStatusCondition(&kn.Status.Conditions, exposureCondition)
		// Evaluate status against the user configuration rather than the
		// runtime view. The runtime view disables an unset generic endpoint so
		// builders do not inherit an OpenShift fallback; status must still
		// distinguish that missing URL from an explicit disable.
		monitoringCondition := r.monitoringCondition(ctx, kn)
		monitoringCondition.ObservedGeneration = kn.Generation
		meta.SetStatusCondition(&kn.Status.Conditions, monitoringCondition)
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type: kubernautv1alpha2.ConditionServicesDeployed, Status: metav1.ConditionTrue,
			Reason: ReasonManifestsApplied, Message: "All service manifests applied",
			ObservedGeneration: kn.Generation,
		})
	})
}

// monitoringConfigView prevents generic clusters from inheriting OpenShift's
// well-known monitoring endpoints. Explicit endpoint URLs remain enabled on
// any cluster; an unset endpoint is auto-enabled only when OpenShift
// capability discovery positively succeeds.
func (r *KubernautReconciler) monitoringConfigView(ctx context.Context, knV2 *kubernautv1alpha2.Kubernaut) *kubernautv1alpha2.Kubernaut {
	view := knV2.DeepCopy()
	if r.openShiftPlatformDetected(ctx) {
		return view
	}
	if view.Spec.Monitoring.Prometheus.URL == "" {
		view.Spec.Monitoring.Prometheus.Enabled = ptr.To(false)
	}
	if view.Spec.Monitoring.AlertManager.URL == "" {
		view.Spec.Monitoring.AlertManager.Enabled = ptr.To(false)
	}
	return view
}

func (r *KubernautReconciler) monitoringCondition(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) metav1.Condition {
	prometheus := kn.Spec.Monitoring.Prometheus
	alertManager := kn.Spec.Monitoring.AlertManager
	if !prometheus.PrometheusEnabled() && !alertManager.AlertManagerEnabled() {
		return metav1.Condition{
			Type:    kubernautv1alpha2.ConditionMonitoringReady,
			Status:  metav1.ConditionTrue,
			Reason:  ReasonMonitoringDisabled,
			Message: "monitoring integrations are explicitly disabled",
		}
	}

	openShift := r.openShiftPlatformDetected(ctx)
	if prometheus.PrometheusEnabled() && prometheus.URL == "" && !openShift {
		return metav1.Condition{
			Type:    kubernautv1alpha2.ConditionMonitoringReady,
			Status:  metav1.ConditionFalse,
			Reason:  ReasonMonitoringUnavailable,
			Message: "Prometheus URL is required on generic Kubernetes when OpenShift monitoring was not discovered",
		}
	}
	if alertManager.AlertManagerEnabled() && alertManager.URL == "" && !openShift {
		return metav1.Condition{
			Type:    kubernautv1alpha2.ConditionMonitoringReady,
			Status:  metav1.ConditionFalse,
			Reason:  ReasonMonitoringUnavailable,
			Message: "AlertManager URL is required on generic Kubernetes when OpenShift monitoring was not discovered",
		}
	}
	if prometheus.PrometheusEnabled() {
		missing := make([]string, 0, 2)
		if !r.hasCRD(ctx, "servicemonitors.monitoring.coreos.com") {
			missing = append(missing, "ServiceMonitor")
		}
		if !r.hasCRD(ctx, "prometheusrules.monitoring.coreos.com") {
			missing = append(missing, "PrometheusRule")
		}
		if len(missing) > 0 {
			return metav1.Condition{
				Type:    kubernautv1alpha2.ConditionMonitoringReady,
				Status:  metav1.ConditionFalse,
				Reason:  ReasonMonitoringUnavailable,
				Message: fmt.Sprintf("Prometheus Operator APIs are unavailable: %s", strings.Join(missing, ", ")),
			}
		}
	}
	return metav1.Condition{
		Type:    kubernautv1alpha2.ConditionMonitoringReady,
		Status:  metav1.ConditionTrue,
		Reason:  ReasonMonitoringAvailable,
		Message: "configured monitoring integrations are available",
	}
}

func (r *KubernautReconciler) deployWorkflowNamespace(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	wfNs := resources.WorkflowNamespace(kn)
	resources.StampOwnership(kn, wfNs)
	existing := &corev1.Namespace{}
	if err := r.ownershipReader().Get(ctx, types.NamespacedName{Name: wfNs.Name}, existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("checking workflow namespace: %w", err)
		}
		if err := r.Create(ctx, wfNs); err == nil {
			r.resourceLogger(ctx, kn, wfNs).Info("resource created")
			return nil
		} else if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating workflow namespace: %w", err)
		}
		if err := r.ownershipReader().Get(ctx, client.ObjectKeyFromObject(wfNs), existing); err != nil {
			return fmt.Errorf("reading raced workflow namespace: %w", err)
		}
	}

	// #514: administrator namespaces are read-only inputs, not adoption targets.
	// #208's restricted PSA requirement still applies, but only an authorized
	// operator namespace may be mutated to converge those labels.
	if resources.ResourceOwnershipError(kn, existing, false) != nil {
		// Read-only reuse is not a fallback for contradictory operator identity
		// or an invalid owner/terminating namespace; see the #514 contract.
		if administratorWorkflowNamespaceReady(existing) {
			r.resourceLogger(ctx, kn, existing).Info("reusing administrator workflow namespace read-only")
			return nil
		}
		return r.checkResourceOwnership(ctx, kn, existing, false)
	}
	// Authorization above requires complete ownership labels, so this map is
	// already nonnil. Unmarked administrator namespaces are never mutated here.
	changed := resources.EnsureRestrictedPSALabels(existing.Labels)
	if changed || !ownershipMetadataMatches(wfNs, existing) {
		resources.StampOwnership(kn, existing)
		logf.FromContext(ctx).Info("setting restricted pod security labels on workflow namespace", "namespace", existing.Name)
		if err := r.Update(ctx, existing); err != nil {
			return fmt.Errorf("patching restricted PSA labels on workflow namespace: %w", err)
		}
	}
	return nil
}

func (r *KubernautReconciler) deployServiceAccounts(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	for _, component := range resources.AllComponents() {
		sa := resources.ServiceAccount(kn, component)
		if err := r.ensureNamespaced(ctx, kn, sa); err != nil {
			return fmt.Errorf("ensuring SA %s: %w", component, err)
		}
	}
	wfRunnerSA := resources.WorkflowRunnerServiceAccount(kn)
	if err := r.ensureUnowned(ctx, kn, wfRunnerSA); err != nil {
		return fmt.Errorf("ensuring workflow runner SA: %w", err)
	}
	return nil
}

func (r *KubernautReconciler) deployRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	if err := r.deployCoreRBAC(ctx, kn, knV2); err != nil {
		return err
	}
	if err := r.deployWorkflowRBAC(ctx, kn); err != nil {
		return err
	}
	if err := r.deployToggleRBAC(ctx, kn); err != nil {
		return err
	}
	return r.deleteLegacyRBACRolesConfigMap(ctx, kn)
}

// deployCoreRBAC provisions namespace-scoped Roles/RoleBindings and client
// bindings before ClusterRoles/ClusterRoleBindings. The ordering is deliberate:
// replacement namespace-scoped catalog permissions must exist before the KA
// ClusterRole loses its legacy cluster-wide catalog reads.
func (r *KubernautReconciler) deployCoreRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	if err := r.deployNamespacedCoreRBAC(ctx, kn, knV2); err != nil {
		return err
	}
	if err := r.deployClusterScopedCoreRBAC(ctx, kn, knV2); err != nil {
		return err
	}
	if err := r.deployMCPGatewayNamespaceRBAC(ctx, kn, knV2); err != nil {
		return err
	}
	return r.deployAdditionalComponentRBAC(ctx, kn, knV2)
}

// inventoryReadSourceRoles resolves the administrator-approved Gateway source
// ClusterRoles used to derive AF's separate metadata-inventory boundary. A
// missing source is handled by the existing additional-RBAC status path; it is
// deliberately omitted from the projection rather than represented by stale
// rules. Other read failures are returned after the safe built-in projection
// is reconciled by deployClusterScopedCoreRBAC.
func (r *KubernautReconciler) inventoryReadSourceRoles(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) ([]rbacv1.ClusterRole, error) {
	if kn == nil || knV2 == nil || !kn.Spec.APIFrontendEnabled() {
		return nil, nil
	}

	roleNames := deduplicate(knV2.Spec.AdditionalClusterRoles)
	roles := make([]rbacv1.ClusterRole, 0, len(roleNames))
	for _, roleName := range roleNames {
		role := &rbacv1.ClusterRole{}
		if err := r.Get(ctx, types.NamespacedName{Name: roleName}, role); err != nil {
			if apierrors.IsNotFound(err) {
				logf.FromContext(ctx).Info("inventory source ClusterRole not found; omitting from projection",
					"clusterRole", roleName, "namespace", kn.Namespace, "name", kn.Name,
					"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
				continue
			}
			return nil, fmt.Errorf("reading inventory source ClusterRole %s: %w", roleName, err)
		}
		roles = append(roles, *role)
	}
	return roles, nil
}

// deployClusterScopedCoreRBAC ensures the always-computed ClusterRoles/
// ClusterRoleBindings and prunes any orphaned by a feature toggle-off
// (#341) in the same pass.
func (r *KubernautReconciler) deployClusterScopedCoreRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	desiredCRs := resources.ClusterRoles(kn, knV2)
	additionalRoles, sourceErr := r.inventoryReadSourceRoles(ctx, kn, knV2)
	if inventoryRole := resources.APIFrontendInventoryReadClusterRole(kn, additionalRoles); inventoryRole != nil {
		desiredCRs = append(desiredCRs, inventoryRole)
	}
	for _, cr := range desiredCRs {
		if err := r.ensureUnowned(ctx, kn, cr); err != nil {
			return fmt.Errorf("ensuring ClusterRole %s: %w", cr.Name, err)
		}
	}
	desiredCRBs := resources.ClusterRoleBindings(kn, knV2)
	for _, crb := range desiredCRBs {
		if err := r.ensureUnowned(ctx, kn, crb); err != nil {
			return fmt.Errorf("ensuring CRB %s: %w", crb.Name, err)
		}
	}
	if inventoryBinding := resources.APIFrontendInventoryReadClusterRoleBinding(kn); inventoryBinding != nil {
		if err := r.ensureUnowned(ctx, kn, inventoryBinding); err != nil {
			return fmt.Errorf("ensuring AF inventory CRB %s: %w", inventoryBinding.Name, err)
		}
		desiredCRBs = append(desiredCRBs, inventoryBinding)
	}
	if errs := r.pruneOrphanedCoreClusterRBAC(ctx, kn, desiredCRs, desiredCRBs); len(errs) > 0 {
		return fmt.Errorf("pruning orphaned core cluster RBAC: %w", errors.Join(errs...))
	}
	if sourceErr != nil {
		return fmt.Errorf("resolving AF inventory source ClusterRoles: %w", sourceErr)
	}
	return nil
}

// deployNamespacedCoreRBAC ensures the namespace-scoped Roles/RoleBindings
// and DataStorage/KubernautAgent client bindings.
func (r *KubernautReconciler) deployNamespacedCoreRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	for _, role := range resources.NamespaceRoles(kn, knV2) {
		if err := r.ensureNamespaced(ctx, kn, role); err != nil {
			return fmt.Errorf("ensuring ns role %s: %w", role.Name, err)
		}
	}
	for _, rb := range resources.NamespaceRoleBindings(kn, knV2) {
		if err := r.ensureNamespaced(ctx, kn, rb); err != nil {
			return fmt.Errorf("ensuring ns rolebinding %s: %w", rb.Name, err)
		}
	}
	for _, rb := range resources.DataStorageClientRoleBindings(kn) {
		if err := r.ensureNamespaced(ctx, kn, rb); err != nil {
			return fmt.Errorf("ensuring ds client rb %s: %w", rb.Name, err)
		}
	}
	// #655 scope extension: the AIAnalysis→Kubernaut Agent channel is the
	// AgentSession CRD via the Kubernetes API server (DD-AA-KA-001) — no
	// HTTP client reads the kubernaut-agent-client grant, so the aianalysis
	// RoleBinding is no longer rendered; prune it from existing installs.
	if err := r.deleteIfExists(ctx, kn, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernaut-agent-client-aianalysis", Namespace: kn.Namespace},
	}); err != nil {
		return fmt.Errorf("removing stale aianalysis KA client RoleBinding: %w", err)
	}
	if kn.Spec.APIFrontendEnabled() {
		if err := r.ensureNamespaced(ctx, kn, resources.KubernautAgentClientAPIfrontendRoleBinding(kn)); err != nil {
			return err
		}
	} else if err := r.pruneStaleAPIFrontendWorkflowCatalogRBAC(ctx, kn); err != nil {
		return err
	}
	catalogRoles, catalogRoleBindings := resources.TrustedWorkflowCatalogRBAC(kn)
	// Reconcile each catalog grant as a Role/RoleBinding pair. In addition to
	// ensuring every binding references an already-created Role, this preserves
	// the sequential failure boundary: AIA's complete grant remains usable when
	// a later RO grant fails, while workloads remain blocked by the returned
	// error until the same CR retries successfully.
	for i, role := range catalogRoles {
		if err := r.ensureNamespaced(ctx, kn, role); err != nil {
			return fmt.Errorf("ensuring workflow catalog role %s: %w", role.Name, err)
		}
		rb := catalogRoleBindings[i]
		if err := r.ensureNamespaced(ctx, kn, rb); err != nil {
			return fmt.Errorf("ensuring workflow catalog rolebinding %s: %w", rb.Name, err)
		}
	}
	return nil
}

// pruneStaleAPIFrontendWorkflowCatalogRBAC removes the optional catalog grant
// after APIFrontend is disabled. The desired catalog builder omits the grant
// in that state, so this explicit name-based cleanup closes the enabled-to-
// disabled transition without affecting the always-on catalog grants.
func (r *KubernautReconciler) pruneStaleAPIFrontendWorkflowCatalogRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	roleName, bindingName := resources.APIFrontendWorkflowCatalogRBACNames(kn)
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: roleName, Namespace: kn.Namespace}}
	if err := r.deleteIfExists(ctx, kn, role); err != nil {
		return fmt.Errorf("removing stale APIFrontend workflow catalog role: %w", err)
	}
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: kn.Namespace}}
	if err := r.deleteIfExists(ctx, kn, binding); err != nil {
		return fmt.Errorf("removing stale APIFrontend workflow catalog rolebinding: %w", err)
	}
	return nil
}

// namesOf returns the Name of every object in objs as a lookup set, used to
// build the "desired" side of a label-selector prune diff.
func namesOf[T client.Object](objs []T) map[string]bool {
	names := make(map[string]bool, len(objs))
	for _, o := range objs {
		names[o.GetName()] = true
	}
	return names
}

// pointersOf converts a value slice -- as returned by a
// client.ObjectList's .Items field, e.g. rbacv1.ClusterRoleList.Items -- into
// a slice of pointers, since only the pointer type implements client.Object.
func pointersOf[T any](items []T) []*T {
	out := make([]*T, len(items))
	for i := range items {
		out[i] = &items[i]
	}
	return out
}

// pruneUndesired deletes every element of live whose name is not present in
// desiredNames, logging each successful deletion (object kind + name, per
// AGENTS.md's operator audit-trace requirement -- deleteIfExists itself is
// silent) and returning one wrapped error per failed deletion. kind is used
// for both the log/error context and is expected to be a stable, human
// -readable object-kind label (e.g. "ClusterRole"). Shared by
// pruneOrphanedCoreClusterRBAC (#341) and
// pruneOrphanedAdditionalComponentRBAC (#277) so the list-diff-delete shape
// is defined once regardless of which RBAC object kind is being pruned.
func pruneUndesired[T client.Object](r *KubernautReconciler, ctx context.Context, kn *kubernautv1alpha2.Kubernaut, kind string, live []T, desiredNames map[string]bool) []error {
	var errs []error
	for _, obj := range live {
		if desiredNames[obj.GetName()] {
			continue
		}
		if err := r.deleteIfExists(ctx, kn, obj); err != nil {
			errs = append(errs, fmt.Errorf("pruning orphaned %s %s: %w", kind, obj.GetName(), err))
			continue
		}
	}
	return errs
}

// pruneOrphanedCoreClusterRBAC deletes any ClusterRole/ClusterRoleBinding
// carrying LabelCoreClusterRBAC for this instance that is not present in
// desiredCRs/desiredCRBs (#341). It replaces a family of dedicated,
// static-name delete functions that each had to be kept in sync by hand
// whenever a conditionally-gated entry was added to
// resources.ClusterRoles()/ClusterRoleBindings() -- FMC's #1993
// auth-middleware/scope-check-client pair shipped without one, leaking on
// disable. A single label-selector diff instead closes the gap uniformly
// for every current and future entry in those two aggregators.
//
// Passing nil/empty desired slices (as the finalizer path does via
// deleteCoreClusterRBAC) prunes every labeled object unconditionally,
// regardless of the instance's current spec -- appropriate when the
// instance itself is being deleted.
func (r *KubernautReconciler) pruneOrphanedCoreClusterRBAC(
	ctx context.Context, kn *kubernautv1alpha2.Kubernaut,
	desiredCRs []*rbacv1.ClusterRole, desiredCRBs []*rbacv1.ClusterRoleBinding,
) []error {
	var errs []error
	selector := client.MatchingLabels{
		resources.LabelCoreClusterRBAC: resources.LabelValueTrue,
		"app.kubernetes.io/instance":   kn.Name,
	}

	liveCRs := &rbacv1.ClusterRoleList{}
	if err := r.List(ctx, liveCRs, selector); err != nil {
		return append(errs, fmt.Errorf("listing core ClusterRoles for pruning: %w", err))
	}
	errs = append(errs, pruneUndesired(r, ctx, kn, "ClusterRole", pointersOf(liveCRs.Items), namesOf(desiredCRs))...)

	liveCRBs := &rbacv1.ClusterRoleBindingList{}
	if err := r.List(ctx, liveCRBs, selector); err != nil {
		return append(errs, fmt.Errorf("listing core ClusterRoleBindings for pruning: %w", err))
	}
	errs = append(errs, pruneUndesired(r, ctx, kn, "ClusterRoleBinding", pointersOf(liveCRBs.Items), namesOf(desiredCRBs))...)

	return errs
}

// deployMCPGatewayNamespaceRBAC provisions the namespace-scoped Roles/
// RoleBindings for FMC/SP/AF/EM's MCP Gateway CRD reads (#224 Finding 5,
// extended to AF/EM by #227). FMC's cluster-scoped ClusterRole/
// ClusterRoleBinding naturally drop out of
// resources.ClusterRoles()/ClusterRoleBindings() once its effective
// the MCP Gateway namespace resolves (the entire ClusterRole is MCP-Gateway-only),
// and deployCoreRBAC's generic prune (#341) removes the now-stale objects in
// the same reconcile -- no dedicated delete is needed here. SP/AF/EM's
// ClusterRoles are always present (they carry unconditional core rules
// too), so ensureUnowned naturally drops their MCP Gateway rules in place
// once each component's effective namespace resolves.
//
// #341's name-only prune isn't sufficient for these namespace-scoped
// objects: the same role name (e.g. "<instance>-fleetmetadatacache-
// mcpgateway") is expected to exist in a *different* namespace after an
// administrator changes the effective MCP Gateway namespace, so
// pruneOrphanedMCPGatewayNamespaceRBAC (#354) diffs by (namespace, name)
// instead of name alone.
func (r *KubernautReconciler) deployMCPGatewayNamespaceRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	roles, rbs := resources.MCPGatewayNamespaceRBAC(kn, knV2)
	for _, role := range roles {
		if err := r.ensureUnowned(ctx, kn, role); err != nil {
			return fmt.Errorf("ensuring mcp gateway namespace role %s/%s: %w", role.Namespace, role.Name, err)
		}
	}
	for _, rb := range rbs {
		if err := r.ensureUnowned(ctx, kn, rb); err != nil {
			return fmt.Errorf("ensuring mcp gateway namespace rolebinding %s/%s: %w", rb.Namespace, rb.Name, err)
		}
	}

	if errs := r.pruneOrphanedMCPGatewayNamespaceRBAC(ctx, kn, roles, rbs); len(errs) > 0 {
		return fmt.Errorf("pruning orphaned mcp gateway namespace RBAC: %w", errors.Join(errs...))
	}

	return nil
}

// namespacedKeysOf returns the (namespace, name) of every object in objs as
// a lookup set, used to build the "desired" side of a namespace-aware
// label-selector prune diff (#354) -- unlike namesOf, this distinguishes a
// same-named object across different namespaces, since a role name
// legitimately recurs in a new namespace after an MCP Gateway namespace
// change while the old namespace's copy becomes orphaned.
func namespacedKeysOf[T client.Object](objs []T) map[types.NamespacedName]bool {
	keys := make(map[types.NamespacedName]bool, len(objs))
	for _, o := range objs {
		keys[types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}] = true
	}
	return keys
}

// pruneUndesiredNamespaced deletes every element of live whose (namespace,
// name) is not present in desiredKeys, mirroring pruneUndesired's logging
// and error-wrapping shape (#341) but keyed on the full NamespacedName so a
// same-named object in a since-abandoned namespace is correctly treated as
// orphaned even though an object with the same name is still desired
// elsewhere.
func pruneUndesiredNamespaced[T client.Object](r *KubernautReconciler, ctx context.Context, kn *kubernautv1alpha2.Kubernaut, kind string, live []T, desiredKeys map[types.NamespacedName]bool) []error {
	var errs []error
	for _, obj := range live {
		key := types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
		if desiredKeys[key] {
			continue
		}
		if err := r.deleteIfExists(ctx, kn, obj); err != nil {
			errs = append(errs, fmt.Errorf("pruning orphaned %s %s: %w", kind, key, err))
			continue
		}
	}
	return errs
}

// pruneOrphanedMCPGatewayNamespaceRBAC deletes any Role/RoleBinding carrying
// LabelMCPGatewayNamespaceRBAC for this instance whose (namespace, name) is
// not present in desiredRoles/desiredRBs (#354). Lists across all
// namespaces since the whole point is to catch a stale copy left behind in
// a namespace the component no longer targets.
//
// Passing nil/empty desired slices (as the finalizer path does via
// deleteMCPGatewayNamespaceRBAC) prunes every labeled object for this
// instance unconditionally, regardless of which namespace the current spec
// resolves to -- necessary because recomputing desired state from the
// current spec at delete time can miss a namespace the CR pointed at
// earlier in its lifetime but was never reconciled away from before
// deletion began.
func (r *KubernautReconciler) pruneOrphanedMCPGatewayNamespaceRBAC(
	ctx context.Context, kn *kubernautv1alpha2.Kubernaut,
	desiredRoles []*rbacv1.Role, desiredRBs []*rbacv1.RoleBinding,
) []error {
	var errs []error
	selector := client.MatchingLabels{
		resources.LabelMCPGatewayNamespaceRBAC: resources.LabelValueTrue,
		"app.kubernetes.io/instance":           kn.Name,
	}

	liveRoles := &rbacv1.RoleList{}
	if err := r.List(ctx, liveRoles, selector); err != nil {
		return append(errs, fmt.Errorf("listing mcp gateway namespace Roles for pruning: %w", err))
	}
	errs = append(errs, pruneUndesiredNamespaced(r, ctx, kn, "Role", pointersOf(liveRoles.Items), namespacedKeysOf(desiredRoles))...)

	liveRBs := &rbacv1.RoleBindingList{}
	if err := r.List(ctx, liveRBs, selector); err != nil {
		return append(errs, fmt.Errorf("listing mcp gateway namespace RoleBindings for pruning: %w", err))
	}
	errs = append(errs, pruneUndesiredNamespaced(r, ctx, kn, "RoleBinding", pointersOf(liveRBs.Items), namespacedKeysOf(desiredRBs))...)

	return errs
}

// additionalRBACComponentSA pairs a component name with its ServiceAccount
// name for spec.additionalClusterRoles binding (#277).
type additionalRBACComponentSA struct {
	name string
	sa   string
}

// additionalRBACComponents returns the components eligible for
// spec.additionalClusterRoles bindings (#277): KA and EM are always
// active; Gateway only when spec.gateway.enabled=true, since a disabled
// Gateway has no ServiceAccount worth binding to.
func additionalRBACComponents(knV2 *kubernautv1alpha2.Kubernaut) []additionalRBACComponentSA {
	comps := []additionalRBACComponentSA{
		{name: resources.ComponentKubernautAgent, sa: resources.ServiceAccountName(resources.ComponentKubernautAgent)},
		{name: resources.ComponentEffectivenessMonitor, sa: resources.ServiceAccountName(resources.ComponentEffectivenessMonitor)},
	}
	if knV2.Spec.GatewayEnabled() {
		comps = append(comps, additionalRBACComponentSA{name: resources.ComponentGateway, sa: resources.ServiceAccountName(resources.ComponentGateway)})
	}
	return comps
}

// deployAdditionalComponentRBAC ensures user-specified additional
// ClusterRoleBindings (spec.additionalClusterRoles, #277) across every
// applicable component's ServiceAccount (KA, EM, and Gateway when
// enabled), prunes any that are no longer desired -- whether a role name
// was removed from the spec or a component itself was disabled --
// validates that referenced ClusterRoles exist, and updates status +
// conditions.
func (r *KubernautReconciler) deployAdditionalComponentRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	desiredNames := deduplicate(knV2.Spec.AdditionalClusterRoles)
	boundSet := kn.Status.BoundAdditionalClusterRoles
	components := additionalRBACComponents(knV2)

	desiredCRBs := make([]*rbacv1.ClusterRoleBinding, 0, len(desiredNames)*len(components))
	for _, comp := range components {
		for _, crName := range desiredNames {
			crb := resources.AdditionalComponentCRB(kn, comp.name, comp.sa, crName)
			if err := r.ensureUnowned(ctx, kn, crb); err != nil {
				return fmt.Errorf("ensuring additional CRB for %s/%s: %w", comp.name, crName, err)
			}
			desiredCRBs = append(desiredCRBs, crb)
		}
	}

	if errs := r.pruneOrphanedAdditionalComponentRBAC(ctx, kn, desiredCRBs); len(errs) > 0 {
		return fmt.Errorf("pruning orphaned additional component RBAC: %w", errors.Join(errs...))
	}
	r.recordAdditionalRBACBoundEvents(kn, desiredNames, boundSet, len(components))

	missingRoles, err := r.detectMissingClusterRoles(ctx, desiredNames)
	if err != nil {
		return err
	}

	if err := r.patchStatus(ctx, kn, func() {
		kn.Status.BoundAdditionalClusterRoles = desiredNames
		if len(desiredNames) == 0 {
			meta.RemoveStatusCondition(&kn.Status.Conditions, kubernautv1alpha2.ConditionAdditionalRBACBound)
			return
		}
		meta.SetStatusCondition(&kn.Status.Conditions, additionalRBACCondition(kn.Generation, desiredNames, missingRoles, len(components)))
	}); err != nil {
		return fmt.Errorf("patching additional RBAC status: %w", err)
	}

	if len(missingRoles) > 0 {
		r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, "AdditionalRBACPartial", "Reconcile",
			"ClusterRoles not found: %v", missingRoles)
	}

	return nil
}

// pruneOrphanedAdditionalComponentRBAC deletes any ClusterRoleBinding
// carrying LabelAdditionalComponentRBAC for this instance that is not
// present in desiredCRBs (#277 -- generalized from the KA-only,
// status-diff-based pruneStaleAdditionalAgentCRBs, mirroring #341's
// pruneOrphanedCoreClusterRBAC pattern). Listing live objects by label
// instead of diffing against kn.Status.BoundAdditionalClusterRoles (which
// only ever tracked role *names*, not which components they were bound to)
// also closes a latent leak this generalization would otherwise introduce:
// if Gateway is later disabled, its component's CRBs simply drop out of
// desiredCRBs and are pruned in the same pass.
//
// Passing a nil/empty desiredCRBs (as the finalizer path does) prunes every
// labeled object for this instance unconditionally.
func (r *KubernautReconciler) pruneOrphanedAdditionalComponentRBAC(
	ctx context.Context, kn *kubernautv1alpha2.Kubernaut, desiredCRBs []*rbacv1.ClusterRoleBinding,
) []error {
	liveCRBs := &rbacv1.ClusterRoleBindingList{}
	if err := r.List(ctx, liveCRBs, client.MatchingLabels{
		resources.LabelAdditionalComponentRBAC: resources.LabelValueTrue,
		"app.kubernetes.io/instance":           kn.Name,
	}); err != nil {
		return []error{fmt.Errorf("listing additional component CRBs for pruning: %w", err)}
	}
	return pruneUndesired(r, ctx, kn, "additional component ClusterRoleBinding", pointersOf(liveCRBs.Items), namesOf(desiredCRBs))
}

// recordAdditionalRBACBoundEvents emits a "bound" event for every entry in
// desiredSet that was not already present in boundSet from a prior reconcile.
func (r *KubernautReconciler) recordAdditionalRBACBoundEvents(kn *kubernautv1alpha2.Kubernaut, desiredSet, boundSet []string, componentCount int) {
	for _, crName := range desiredSet {
		if !contains(boundSet, crName) {
			r.Recorder.Eventf(kn, nil, corev1.EventTypeNormal, "AdditionalRBACBound", "Reconcile",
				"Bound ClusterRole %s to %d component(s)", crName, componentCount)
		}
	}
}

// detectMissingClusterRoles returns the subset of crNames that do not
// currently exist as ClusterRoles on the cluster.
func (r *KubernautReconciler) detectMissingClusterRoles(ctx context.Context, crNames []string) ([]string, error) {
	var missingRoles []string
	for _, crName := range crNames {
		cr := &rbacv1.ClusterRole{}
		if err := r.Get(ctx, types.NamespacedName{Name: crName}, cr); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("checking ClusterRole %s: %w", crName, err)
			}
			missingRoles = append(missingRoles, crName)
		}
	}
	return missingRoles, nil
}

// additionalRBACCondition builds the ConditionAdditionalRBACBound status
// condition reflecting whether all desired additional ClusterRoles resolved
// to existing ClusterRoles. componentCount is the number of components
// (KA, EM, and Gateway when enabled -- #277) each ClusterRole name is bound
// to; the message spells it out explicitly since a single entry in
// spec.additionalClusterRoles now produces componentCount ClusterRoleBindings,
// not one, which would otherwise read as a discrepancy to an operator
// cross-checking the message against `oc get clusterrolebindings`.
func additionalRBACCondition(generation int64, desiredSet, missingRoles []string, componentCount int) metav1.Condition {
	cond := metav1.Condition{
		Type:               kubernautv1alpha2.ConditionAdditionalRBACBound,
		ObservedGeneration: generation,
	}
	if len(missingRoles) > 0 {
		cond.Status = metav1.ConditionFalse
		cond.Reason = ReasonAdditionalRBACPartialBound
		cond.Message = fmt.Sprintf("ClusterRoleBindings created but ClusterRoles not found: %v", missingRoles)
		return cond
	}
	cond.Status = metav1.ConditionTrue
	cond.Reason = ReasonAdditionalRBACFullyBound
	cond.Message = fmt.Sprintf("%d additional ClusterRole(s) bound across %d component(s) (%d ClusterRoleBindings)",
		len(desiredSet), componentCount, len(desiredSet)*componentCount)
	return cond
}

// deployToolRBAC's former responsibilities (persona tool ClusterRoles and
// user-facing ClusterRoleBindings, #118) were removed by #682/#684: the
// operator now renders roles only and never a user-facing binding. The
// legacy apifrontend-rbac-roles ConfigMap orphan cleanup from #118 is kept
// below so pre-SAR upgrades stay clean.
func (r *KubernautReconciler) deleteLegacyRBACRolesConfigMap(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	legacyCM := &corev1.ConfigMap{}
	legacyCM.Name = "apifrontend-rbac-roles"
	legacyCM.Namespace = kn.Namespace
	if err := r.deleteIfExists(ctx, kn, legacyCM); err != nil {
		return fmt.Errorf("deleting orphaned apifrontend-rbac-roles ConfigMap: %w", err)
	}
	return nil
}

func deduplicate(ss []string) []string {
	if len(ss) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ss))
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// deployWorkflowRBAC provisions roles and bindings in the workflow namespace.
func (r *KubernautReconciler) deployWorkflowRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	wfRoles, wfRBs := resources.WorkflowNamespaceRBAC(kn)
	for _, role := range wfRoles {
		if err := r.ensureUnowned(ctx, kn, role); err != nil {
			return fmt.Errorf("ensuring wf role %s: %w", role.Name, err)
		}
	}
	for _, rb := range wfRBs {
		if err := r.ensureUnowned(ctx, kn, rb); err != nil {
			return fmt.Errorf("ensuring wf rb %s: %w", rb.Name, err)
		}
	}
	return nil
}

// deployToggleRBAC handles feature-flag-dependent RBAC: Ansible on/off.
// Cleanup errors are collected and returned so the reconcile loop retries
// (stale RBAC is a security concern).
func (r *KubernautReconciler) deployToggleRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	cr, crb := resources.AnsibleRBAC(kn)
	if kn.Spec.WorkflowExecution.Ansible.Enabled {
		if err := r.ensureUnowned(ctx, kn, cr); err != nil {
			return fmt.Errorf("ensuring AWX ClusterRole: %w", err)
		}
		if err := r.ensureUnowned(ctx, kn, crb); err != nil {
			return fmt.Errorf("ensuring AWX CRB: %w", err)
		}
	}

	var errs []error
	if !kn.Spec.WorkflowExecution.Ansible.Enabled {
		errs = append(errs, r.pruneStaleAnsibleRBAC(ctx, kn, cr, crb)...)
	}
	if !kn.Spec.GatewayEnabled() {
		errs = append(errs, r.pruneStaleGatewayRBAC(ctx, kn)...)
	}

	if len(errs) > 0 {
		return fmt.Errorf("toggle cleanup: %w", errors.Join(errs...))
	}
	return nil
}

// pruneStaleAnsibleRBAC deletes the AWX ClusterRole/ClusterRoleBinding when
// Ansible integration is disabled.
func (r *KubernautReconciler) pruneStaleAnsibleRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, cr *rbacv1.ClusterRole, crb *rbacv1.ClusterRoleBinding) []error {
	var errs []error
	if err := r.deleteIfExists(ctx, kn, cr); err != nil {
		errs = append(errs, fmt.Errorf("removing stale AWX ClusterRole: %w", err))
	}
	if err := r.deleteIfExists(ctx, kn, crb); err != nil {
		errs = append(errs, fmt.Errorf("removing stale AWX CRB: %w", err))
	}
	return errs
}

// pruneStaleGatewayRBAC deletes the namespaced DataStorage-client
// RoleBinding when the gateway component is disabled. Gateway's
// cluster-scoped ClusterRole/ClusterRoleBinding (gateway-role,
// gateway-role-binding, alertmanager-gateway-signal-source) are handled by
// deployCoreRBAC's generic prune (#341) instead -- they naturally drop out
// of resources.ClusterRoles()/ClusterRoleBindings() when gateway is
// disabled, so the same label-selector diff that closes the FMC leak covers
// them too, without a dedicated static-name delete list to keep in sync.
func (r *KubernautReconciler) pruneStaleGatewayRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) []error {
	var errs []error
	staleRB := &rbacv1.RoleBinding{}
	staleRB.Name = "data-storage-client-gateway"
	staleRB.Namespace = kn.Namespace
	if err := r.deleteIfExists(ctx, kn, staleRB); err != nil {
		errs = append(errs, fmt.Errorf("removing stale gateway DS client RoleBinding: %w", err))
	}
	return errs
}

// cleanupDisabledGateway removes all namespaced gateway resources when the
// gateway component is disabled via spec.gateway.enabled=false. Cluster-scoped
// RBAC cleanup is handled separately in deployToggleRBAC.
func (r *KubernautReconciler) cleanupDisabledGateway(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	ns := kn.Namespace
	var errs []error

	dep := &appsv1.Deployment{}
	dep.Name = resources.DeploymentName(resources.ComponentGateway)
	dep.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, dep); err != nil {
		errs = append(errs, fmt.Errorf("deleting gateway Deployment: %w", err))
	}

	svc := &corev1.Service{}
	svc.Name = "gateway-service"
	svc.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, svc); err != nil {
		errs = append(errs, fmt.Errorf("deleting gateway Service: %w", err))
	}

	sa := &corev1.ServiceAccount{}
	sa.Name = resources.ServiceAccountName(resources.ComponentGateway)
	sa.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, sa); err != nil {
		errs = append(errs, fmt.Errorf("deleting gateway ServiceAccount: %w", err))
	}

	cm := &corev1.ConfigMap{}
	cm.Name = "gateway-config"
	cm.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, cm); err != nil {
		errs = append(errs, fmt.Errorf("deleting gateway ConfigMap: %w", err))
	}

	if r.hasCRD(ctx, "alertmanagerconfigs.monitoring.coreos.com") {
		amCfg := &monitoringv1alpha1.AlertmanagerConfig{}
		amCfg.Name = "kubernaut-gateway-alerts"
		amCfg.Namespace = ns
		if err := r.deleteIfExists(ctx, kn, amCfg); err != nil {
			errs = append(errs, fmt.Errorf("deleting gateway AlertManagerConfig: %w", err))
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// cleanupDisabledFleetMetadataCache removes FMC's Deployment, Service,
// ConfigMap, and NetworkPolicy when spec.fleetMetadataCache.enabled
// transitions to false. The ServiceAccount and PDB are left in place --
// like AuthWebhook/APIFrontend, FMC's SA is managed unconditionally via
// deployServiceAccounts, and PodDisruptionBudgets already skips inactive
// components on its own. FMC's cluster-scoped ClusterRole/ClusterRoleBinding
// (both the original MCP-Gateway-CRD pair and the #1993 auth-middleware/
// scope-check-client pair) are handled by deployCoreRBAC's generic prune
// (#341), not here.
func (r *KubernautReconciler) cleanupDisabledFleetMetadataCache(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	ns := kn.Namespace
	var errs []error

	dep := &appsv1.Deployment{}
	dep.Name = resources.DeploymentName(resources.ComponentFleetMetadataCache)
	dep.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, dep); err != nil {
		errs = append(errs, fmt.Errorf("deleting fleetmetadatacache Deployment: %w", err))
	}

	svc := &corev1.Service{}
	svc.Name = "fleetmetadatacache-service"
	svc.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, svc); err != nil {
		errs = append(errs, fmt.Errorf("deleting fleetmetadatacache Service: %w", err))
	}

	cm := &corev1.ConfigMap{}
	cm.Name = "fleetmetadatacache-config"
	cm.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, cm); err != nil {
		errs = append(errs, fmt.Errorf("deleting fleetmetadatacache ConfigMap: %w", err))
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// cleanupDisabledConsole removes Console's namespaced workload, service, and
// configuration when spec.console.enabled transitions to false.
func (r *KubernautReconciler) cleanupDisabledConsole(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	ns := kn.Namespace
	var errs []error

	dep := &appsv1.Deployment{}
	dep.Name = resources.DeploymentName(resources.ComponentConsole)
	dep.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, dep); err != nil {
		errs = append(errs, fmt.Errorf("deleting console deployment: %w", err))
	}

	svc := &corev1.Service{}
	svc.Name = string(resources.ComponentConsole)
	svc.Namespace = ns
	if err := r.deleteIfExists(ctx, kn, svc); err != nil {
		errs = append(errs, fmt.Errorf("deleting console service: %w", err))
	}

	for _, name := range []string{
		string(resources.ComponentConsole) + "-nginx",
		string(resources.ComponentConsole) + "-oauth2-proxy",
	} {
		cm := &corev1.ConfigMap{}
		cm.Name = name
		cm.Namespace = ns
		if err := r.deleteIfExists(ctx, kn, cm); err != nil {
			errs = append(errs, fmt.Errorf("deleting console config map %s: %w", name, err))
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// deployConfigMaps builds and ensures all service ConfigMaps. Returns a map
// of component name to SHA-256 hash of the ConfigMap data, used to stamp pod
// template annotations and force rolling restarts when config content changes.
func (r *KubernautReconciler) deployConfigMaps(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut, dbName, dbUser, tlsProfile string) (map[string]string, error) {
	tlsOpt := resources.WithTLSProfile(tlsProfile)

	configMaps, cmHashes, err := buildCoreConfigMaps(kn, knV2, tlsOpt, dbName, dbUser)
	if err != nil {
		return nil, err
	}

	configMaps, err = r.appendOptionalComponentConfigMaps(kn, knV2, tlsOpt, configMaps, cmHashes)
	if err != nil {
		return nil, err
	}
	configMaps = appendServiceCAConfigMaps(kn, configMaps)

	consoleCM := func(name string) bool {
		return name == string(resources.ComponentConsole)+"-oauth2-proxy" ||
			name == string(resources.ComponentConsole)+"-nginx"
	}

	for _, cm := range configMaps {
		if err := r.ensureNamespaced(ctx, kn, cm); err != nil {
			return nil, fmt.Errorf("ensuring ConfigMap %s: %w", cm.Name, err)
		}
		if !consoleCM(cm.Name) {
			continue
		}
		// The nginx and alpha configurations are subPath-mounted, so an
		// updated or repaired ConfigMap is not reflected in already-running
		// console containers. The live resourceVersion is therefore folded
		// into the Console pod-template hash on every reconcile, not only
		// when this pass changed the ConfigMap: a revision-read failure (or
		// any other reconcile abort) after a successful repair must not lose
		// the pending roll, and the next reconcile re-reads the same
		// resourceVersion so the hash stays stable in steady state.
		live := &corev1.ConfigMap{}
		if err := r.ownershipReader().Get(ctx, client.ObjectKeyFromObject(cm), live); err != nil {
			return nil, fmt.Errorf("reading console ConfigMap revision: %w", err)
		}
		cmHashes["console"] += "+resourceVersion:" + live.ResourceVersion
	}
	return cmHashes, nil
}

type cmBuilder struct {
	name string
	fn   func() (*corev1.ConfigMap, error)
}

// buildCoreConfigMaps constructs the ConfigMaps that are always considered
// regardless of component toggles: the strategy-table-driven builder set,
// the proactive-signal-mappings ConfigMap, and the
// kubernaut-agent-llm-runtime ConfigMap (whose content hash is folded into
// the kubernaut-agent entry so either change triggers a rollout). Returns
// the accumulated ConfigMap list and their name->hash map, used to stamp pod
// template annotations and force rolling restarts when config content changes.
func buildCoreConfigMaps(
	kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut, tlsOpt resources.ConfigMapOption, dbName, dbUser string,
) ([]*corev1.ConfigMap, map[string]string, error) {
	builders := []cmBuilder{
		{"datastorage", func() (*corev1.ConfigMap, error) {
			return resources.DataStorageConfigMap(kn, knV2, dbName, dbUser, tlsOpt)
		}},
		{"aianalysis", func() (*corev1.ConfigMap, error) { return resources.AIAnalysisConfigMap(kn, knV2, tlsOpt) }},
		{"signalprocessing", func() (*corev1.ConfigMap, error) { return resources.SignalProcessingConfigMap(kn, knV2, tlsOpt) }},
		{"remediationorchestrator", func() (*corev1.ConfigMap, error) { return resources.RemediationOrchestratorConfigMap(kn, knV2, tlsOpt) }},
		{"workflowexecution", func() (*corev1.ConfigMap, error) { return resources.WorkflowExecutionConfigMap(kn, knV2, tlsOpt) }},
		{"effectivenessmonitor", func() (*corev1.ConfigMap, error) { return resources.EffectivenessMonitorConfigMap(kn, knV2, tlsOpt) }},
		{"notification-controller", func() (*corev1.ConfigMap, error) { return resources.NotificationControllerConfigMap(kn, knV2, tlsOpt) }},
		{"notification-routing", func() (*corev1.ConfigMap, error) {
			if kn.Spec.Notification.Routing != nil && kn.Spec.Notification.Routing.ConfigMapName != "" {
				// Caller supplied their own routing ConfigMap (spec.notification.routing.configMapName);
				// the operator must not build/own one. (nil, nil) is a deliberate
				// "nothing to build" sentinel -- the loop below skips nil results.
				return nil, nil //nolint:nilnil
			}
			return resources.NotificationRoutingConfigMap(kn)
		}},
		{"kubernaut-agent", func() (*corev1.ConfigMap, error) { return resources.KubernautAgentConfigMap(kn, knV2, tlsOpt) }},
		{"authwebhook", func() (*corev1.ConfigMap, error) { return resources.AuthWebhookConfigMap(kn, knV2, tlsOpt) }},
	}

	cmHashes := make(map[string]string, len(builders))
	configMaps, err := buildConfigMapSet(builders, make([]*corev1.ConfigMap, 0, len(builders)+2), cmHashes)
	if err != nil {
		return nil, nil, err
	}

	configMaps = append(configMaps, resources.ProactiveSignalMappingsConfigMap(kn))
	llmRuntimeCM, err := resources.KubernautAgentLLMRuntimeConfigMap(kn)
	if err != nil {
		return nil, nil, fmt.Errorf("building kubernaut-agent-llm-runtime ConfigMap: %w", err)
	}
	if llmRuntimeCM != nil {
		llmHash := resources.ConfigMapDataHash(llmRuntimeCM.Data)
		if agentHash, ok := cmHashes["kubernaut-agent"]; ok {
			cmHashes["kubernaut-agent"] = agentHash + "+" + llmHash
		}
		configMaps = append(configMaps, llmRuntimeCM)
	}
	return configMaps, cmHashes, nil
}

// appendOptionalComponentConfigMaps builds and appends ConfigMaps for
// components that are toggled on/off via the CR spec (gateway, apifrontend,
// console, fleetmetadatacache), recording each one's content hash in cmHashes.
func (r *KubernautReconciler) appendOptionalComponentConfigMaps(
	kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut,
	tlsOpt resources.ConfigMapOption, configMaps []*corev1.ConfigMap, cmHashes map[string]string,
) ([]*corev1.ConfigMap, error) {
	builders := make([]cmBuilder, 0, 6)
	if kn.Spec.GatewayEnabled() {
		builders = append(builders, cmBuilder{"gateway", func() (*corev1.ConfigMap, error) {
			return resources.GatewayConfigMap(kn, knV2, tlsOpt)
		}})
	}
	if kn.Spec.APIFrontendEnabled() {
		builders = append(builders, cmBuilder{"apifrontend", func() (*corev1.ConfigMap, error) {
			return resources.APIFrontendConfigMap(kn, knV2)
		}})
	}
	if knV2.Spec.FleetMetadataCacheEnabled() {
		builders = append(builders, cmBuilder{"fleetmetadatacache", func() (*corev1.ConfigMap, error) {
			return resources.FleetMetadataCacheConfigMap(kn, knV2)
		}})
	}
	if kn.Spec.ConsoleEnabled() {
		builders = append(builders,
			cmBuilder{"console", func() (*corev1.ConfigMap, error) {
				return resources.ConsoleNginxConfigMap(kn), nil
			}},
			cmBuilder{"console-oauth2-proxy", func() (*corev1.ConfigMap, error) {
				return resources.ConsoleOAuth2ProxyConfigMap(kn)
			}},
		)
	}

	configMaps, err := buildConfigMapSet(builders, configMaps, cmHashes)
	if err != nil {
		return nil, err
	}
	if kn.Spec.ConsoleEnabled() {
		cmHashes["console"] += "+" + cmHashes["console-oauth2-proxy"]
		delete(cmHashes, "console-oauth2-proxy")
	}
	return configMaps, nil
}

// Both core and optional builders share one fail-closed assembly path. No
// serializer or resource builder is replaced: builder errors retain component
// context, and deliberate nil results remain an explicit opt-out sentinel.
func buildConfigMapSet(builders []cmBuilder, configMaps []*corev1.ConfigMap, cmHashes map[string]string) ([]*corev1.ConfigMap, error) {
	for _, builder := range builders {
		cm, err := builder.fn()
		if err != nil {
			return nil, fmt.Errorf("building %s ConfigMap: %w", builder.name, err)
		}
		if cm == nil {
			continue
		}
		configMaps = append(configMaps, cm)
		cmHashes[builder.name] = resources.ConfigMapDataHash(cm.Data)
	}
	return configMaps, nil
}

// appendServiceCAConfigMaps appends the always-present inter-service CA
// bundle ConfigMap, the operator-computed trust-bundle ConfigMap that
// merges it with the cluster's default ingress/router CA, and the
// per-component service-CA ConfigMaps consumed by mTLS-scraping sidecars.
func appendServiceCAConfigMaps(kn *kubernautv1alpha2.Kubernaut, configMaps []*corev1.ConfigMap) []*corev1.ConfigMap {
	material, err := resources.ResolveTLSMaterial(kn)
	if err == nil && material.Source != resources.TLSMaterialSourceServiceCA {
		// Generic trust ConfigMaps are created by ensureRuntimeTLS after the
		// selected CA has been validated or generated. Do not append empty
		// placeholders here: this builder runs before the runtime TLS adapter
		// and an empty ConfigMap would briefly replace valid trust material.
		return configMaps
	}
	configMaps = append(configMaps, resources.InterServiceCAConfigMap(kn), resources.TrustBundleConfigMap(kn))
	configMaps = append(configMaps,
		resources.EffectivenessMonitorServiceCAConfigMap(kn),
		resources.KubernautAgentServiceCAConfigMap(kn),
		resources.APIFrontendServiceCAConfigMap(kn),
	)
	return configMaps
}

// deployAdmissionWebhooks ensures both MutatingWebhookConfiguration and
// ValidatingWebhookConfiguration. TLS is managed by OCP service-CA: the
// authwebhook-service annotation creates the authwebhook-tls Secret, and
// the inject-cabundle annotation on MWC/VWC injects the CA bundle.
func (r *KubernautReconciler) deployAdmissionWebhooks(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	tlsMaterial resources.TLSMaterial,
	tlsBundle []byte,
) error {
	mwc := mutatingWebhookConfigurationForTLS(kn, tlsMaterial, tlsBundle)
	if err := r.ensureWebhookConfiguration(ctx, kn, mwc); err != nil {
		return fmt.Errorf("ensuring MutatingWebhookConfiguration: %w", err)
	}
	vwc := validatingWebhookConfigurationForTLS(kn, tlsMaterial, tlsBundle)
	if err := r.ensureWebhookConfiguration(ctx, kn, vwc); err != nil {
		return fmt.Errorf("ensuring ValidatingWebhookConfiguration: %w", err)
	}
	return nil
}

func mutatingWebhookConfigurationForTLS(
	kn *kubernautv1alpha2.Kubernaut,
	tlsMaterial resources.TLSMaterial,
	tlsBundle []byte,
) *admissionregistrationv1.MutatingWebhookConfiguration {
	if tlsMaterial.Source == resources.TLSMaterialSourceServiceCA {
		return resources.MutatingWebhookConfiguration(kn)
	}
	if tlsMaterial.Source == resources.TLSMaterialSourceCertManager && resources.CertManagerTLSProvisioningEnabled(kn) {
		return resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)
	}
	if kn.Spec.TLS.Mode == kubernautv1alpha2.TLSModeManual {
		configuration := resources.MutatingWebhookConfiguration(kn)
		delete(configuration.Annotations, resources.OCPServiceCAInjectAnnotation)
		return configuration
	}
	return resources.MutatingWebhookConfigurationWithCABundle(kn, tlsBundle)
}

func validatingWebhookConfigurationForTLS(
	kn *kubernautv1alpha2.Kubernaut,
	tlsMaterial resources.TLSMaterial,
	tlsBundle []byte,
) *admissionregistrationv1.ValidatingWebhookConfiguration {
	if tlsMaterial.Source == resources.TLSMaterialSourceServiceCA {
		return resources.ValidatingWebhookConfiguration(kn)
	}
	if tlsMaterial.Source == resources.TLSMaterialSourceCertManager && resources.CertManagerTLSProvisioningEnabled(kn) {
		return resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn)
	}
	if kn.Spec.TLS.Mode == kubernautv1alpha2.TLSModeManual {
		configuration := resources.ValidatingWebhookConfiguration(kn)
		delete(configuration.Annotations, resources.OCPServiceCAInjectAnnotation)
		return configuration
	}
	return resources.ValidatingWebhookConfigurationWithCABundle(kn, tlsBundle)
}

// ensureWebhookConfiguration preserves fields written by the platform or by
// an external TLS controller. In particular, OpenShift service-ca, cert-manager
// cainjector, and manual administrators all own webhook clientConfig.caBundle;
// a normal desired-object update would erase that field on every reconcile.
func (r *KubernautReconciler) ensureWebhookConfiguration(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, desired client.Object) error {
	live := desired.DeepCopyObject().(client.Object)
	key := client.ObjectKey{Name: desired.GetName(), Namespace: desired.GetNamespace()}
	err := r.Get(ctx, key, live)
	if apierrors.IsNotFound(err) {
		return r.ensureUnowned(ctx, kn, desired)
	}
	if err != nil {
		return fmt.Errorf("getting webhook configuration %s: %w", key, err)
	}
	// #514: authorize the observation before preserving trust or metadata. A
	// later authorized read must not legitimize CA material from a foreign one.
	if err := r.checkResourceOwnership(ctx, kn, live, false); err != nil {
		return err
	}

	desiredAnnotations := desired.GetAnnotations()
	annotations := mergeStringMap(live.GetAnnotations(), desiredAnnotations)
	if _, managed := desiredAnnotations[resources.OCPServiceCAInjectAnnotation]; !managed {
		delete(annotations, resources.OCPServiceCAInjectAnnotation)
	}
	if _, managed := desiredAnnotations["cert-manager.io/inject-ca-from"]; !managed {
		delete(annotations, "cert-manager.io/inject-ca-from")
	}
	desired.SetAnnotations(annotations)
	preserveWebhookCABundle(desired, live)
	return r.ensureUnowned(ctx, kn, desired)
}

func preserveWebhookCABundle(desired, live client.Object) {
	switch desiredConfig := desired.(type) {
	case *admissionregistrationv1.MutatingWebhookConfiguration:
		liveConfig, ok := live.(*admissionregistrationv1.MutatingWebhookConfiguration)
		if !ok {
			return
		}
		for index := range desiredConfig.Webhooks {
			if index < len(liveConfig.Webhooks) && len(desiredConfig.Webhooks[index].ClientConfig.CABundle) == 0 {
				desiredConfig.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), liveConfig.Webhooks[index].ClientConfig.CABundle...)
			}
		}
	case *admissionregistrationv1.ValidatingWebhookConfiguration:
		liveConfig, ok := live.(*admissionregistrationv1.ValidatingWebhookConfiguration)
		if !ok {
			return
		}
		for index := range desiredConfig.Webhooks {
			if index < len(liveConfig.Webhooks) && len(desiredConfig.Webhooks[index].ClientConfig.CABundle) == 0 {
				desiredConfig.Webhooks[index].ClientConfig.CABundle = append([]byte(nil), liveConfig.Webhooks[index].ClientConfig.CABundle...)
			}
		}
	}
}

// componentCMHashKey maps a deployment component name to its corresponding
// ConfigMap hash key (from deployConfigMaps).
var componentCMHashKey = map[string]string{
	resources.ComponentGateway:                 "gateway",
	resources.ComponentDataStorage:             "datastorage",
	resources.ComponentAIAnalysis:              "aianalysis",
	resources.ComponentSignalProcessing:        "signalprocessing",
	resources.ComponentRemediationOrchestrator: "remediationorchestrator",
	resources.ComponentWorkflowExecution:       "workflowexecution",
	resources.ComponentEffectivenessMonitor:    "effectivenessmonitor",
	resources.ComponentNotification:            "notification-controller",
	resources.ComponentKubernautAgent:          "kubernaut-agent",
	resources.ComponentAuthWebhook:             "authwebhook",
	resources.ComponentAPIFrontend:             "apifrontend",
	resources.ComponentConsole:                 "console",
	resources.ComponentFleetMetadataCache:      "fleetmetadatacache",
}

// deployWorkloads creates/updates deployments, services, PDBs, and the OCP
// route. cmHashes maps ConfigMap builder names to content hashes; these are
// stamped as pod template annotations to force rolling restarts when config
// content changes. Returns true if a route was created.
// deploymentBuilderFunc constructs a component Deployment from the
// Kubernaut CR. Used to assemble the list of builders to run in
// deployWorkloads, which varies by which optional components are enabled.
// knV2 supplies Fleet-gated fields for the builders that need them (Fleet's
// entire CRD surface lives in v1alpha2, Fleet v1alpha2 migration); builders
// unrelated to Fleet simply ignore it.
type deploymentBuilderFunc func(*kubernautv1alpha2.Kubernaut, *kubernautv1alpha2.Kubernaut) (*appsv1.Deployment, error)

// enabledDeploymentBuilders returns the deployment builder functions for all
// always-on components plus any toggled-on optional components (gateway,
// apifrontend, console, fleetmetadatacache). When an optional component is
// disabled instead, its namespaced resources are cleaned up here.
func (r *KubernautReconciler) enabledDeploymentBuilders(
	ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut,
) ([]deploymentBuilderFunc, error) {
	depBuilders := []deploymentBuilderFunc{
		func(kn *kubernautv1alpha2.Kubernaut, _ *kubernautv1alpha2.Kubernaut) (*appsv1.Deployment, error) {
			return resources.DataStorageDeployment(kn)
		},
		resources.AIAnalysisDeployment,
		resources.SignalProcessingDeployment,
		resources.RemediationOrchestratorDeployment,
		resources.WorkflowExecutionDeployment,
		resources.EffectivenessMonitorDeployment,
		resources.NotificationDeployment,
		resources.KubernautAgentDeployment,
		resources.AuthWebhookDeployment,
	}
	if kn.Spec.GatewayEnabled() {
		depBuilders = append(depBuilders, resources.GatewayDeployment)
	} else if err := r.cleanupDisabledGateway(ctx, kn); err != nil {
		return nil, fmt.Errorf("cleaning up disabled gateway: %w", err)
	}
	if kn.Spec.APIFrontendEnabled() {
		depBuilders = append(depBuilders, resources.APIFrontendDeployment)
	}
	if kn.Spec.ConsoleEnabled() {
		depBuilders = append(depBuilders, func(kn *kubernautv1alpha2.Kubernaut, _ *kubernautv1alpha2.Kubernaut) (*appsv1.Deployment, error) {
			return resources.ConsoleDeployment(kn)
		})
	} else if err := r.cleanupDisabledConsole(ctx, kn); err != nil {
		return nil, fmt.Errorf("cleaning up disabled console: %w", err)
	}
	if knV2.Spec.FleetMetadataCacheEnabled() {
		depBuilders = append(depBuilders, resources.FleetMetadataCacheDeployment)
	} else if err := r.cleanupDisabledFleetMetadataCache(ctx, kn); err != nil {
		return nil, fmt.Errorf("cleaning up disabled fleetmetadatacache: %w", err)
	}
	return depBuilders, nil
}

// ensureDeployments builds and reconciles each Deployment produced by
// builders, stamping ConfigMap-hash pod-template annotations from cmHashes
// so configuration changes trigger rolling restarts.
func (r *KubernautReconciler) ensureDeployments(
	ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut, builders []deploymentBuilderFunc, cmHashes map[string]string, telemetryRevisions telemetryMaterialRevisionSet,
) error {
	for _, build := range builders {
		dep, err := build(kn, knV2)
		if err != nil {
			return fmt.Errorf("building deployment: %w", err)
		}
		stampConfigMapHash(dep, cmHashes)
		stampTelemetryMaterialRevision(dep, telemetryRevisions)
		stampFleetMCPGatewayMaterialRevision(dep, telemetryRevisions)
		stampDataStorageSigningMaterialRevision(dep, telemetryRevisions)
		stampDataStorageDependencyRevision(dep, telemetryRevisions)
		stampMonitoringMaterialRevision(dep, telemetryRevisions)
		if err := r.ensureNamespaced(ctx, kn, dep); err != nil {
			return fmt.Errorf("ensuring Deployment %s: %w", dep.Name, err)
		}
	}
	return nil
}

// deployWorkloads reconciles namespaced workloads and removes the legacy
// operator-owned API Frontend HPA before handling enabled or disabled extras.
func (r *KubernautReconciler) deployWorkloads(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut, cmHashes map[string]string, telemetryRevisions telemetryMaterialRevisionSet) error {
	if err := r.pruneLegacyAPIFrontendHPAs(ctx, kn); err != nil {
		return err
	}
	if err := r.reconcileNetworkPolicies(ctx, kn, knV2); err != nil {
		return err
	}
	depBuilders, err := r.enabledDeploymentBuilders(ctx, kn, knV2)
	if err != nil {
		return err
	}
	if err := r.ensureDeployments(ctx, kn, knV2, depBuilders, cmHashes, telemetryRevisions); err != nil {
		return err
	}

	if err := r.ensureServices(ctx, kn, knV2); err != nil {
		return err
	}

	for _, pdb := range resources.PodDisruptionBudgets(kn, knV2) {
		if err := r.ensureNamespaced(ctx, kn, pdb); err != nil {
			return fmt.Errorf("ensuring PDB %s: %w", pdb.Name, err)
		}
	}

	dsHPA := resources.DataStorageHPA(kn)
	if err := r.ensureNamespaced(ctx, kn, dsHPA); err != nil {
		return fmt.Errorf("ensuring DS HPA: %w", err)
	}

	if err := r.reconcileMonitoringAndAlerts(ctx, kn, knV2); err != nil {
		return err
	}

	if kn.Spec.APIFrontendEnabled() {
		if err := r.deployAPIFrontendExtras(ctx, kn); err != nil {
			return err
		}
	}

	return nil
}

func (r *KubernautReconciler) ensureServices(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	for _, svc := range resources.Services(kn, knV2) {
		if err := r.ensureNamespaced(ctx, kn, svc); err != nil {
			return fmt.Errorf("ensuring Service %s: %w", svc.Name, err)
		}
		if err := r.clearStaleServingCertErrors(ctx, kn, svc); err != nil {
			return fmt.Errorf("clearing stale serving-cert annotations on %s: %w", svc.Name, err)
		}
	}
	for _, svc := range resources.MetricsServices(kn) {
		if err := r.ensureNamespaced(ctx, kn, svc); err != nil {
			return fmt.Errorf("ensuring metrics Service %s: %w", svc.Name, err)
		}
	}
	if kn.Spec.ConsoleEnabled() {
		if err := r.ensureNamespaced(ctx, kn, resources.ConsoleService(kn)); err != nil {
			return fmt.Errorf("ensuring Console Service: %w", err)
		}
	}
	return nil
}

func (r *KubernautReconciler) reconcileNetworkPolicies(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	if err := policy.ValidateNetworkPoliciesSpec(kn.Spec.NetworkPolicies); err != nil {
		return r.patchNetworkPolicyStatus(ctx, kn, false, err)
	}
	intent, err := policy.BuildIntent(kn.Namespace, resources.ActiveComponents(kn, knV2))
	if err != nil {
		return r.patchNetworkPolicyStatus(ctx, kn, false, err)
	}
	intent.InstanceName = kn.Name
	intent.ScrapeSources = kn.Spec.NetworkPolicies.ScrapeSources
	intent.MetricsPorts = generatedMetricsPorts(kn, knV2)
	intent.IngressOverrides = networkPolicyIngressOverrides(kn.Spec.NetworkPolicies)

	objects, err := policy.Render(intent)
	if err != nil {
		return r.patchNetworkPolicyStatus(ctx, kn, false, err)
	}
	desired, err := r.ensureRenderedNetworkPolicies(ctx, kn, objects)
	if err != nil {
		return r.patchNetworkPolicyStatus(ctx, kn, false, err)
	}
	if err := r.pruneNetworkPolicies(ctx, kn.Namespace, kn.Name, desired); err != nil {
		return r.patchNetworkPolicyStatus(ctx, kn, false, err)
	}
	logf.FromContext(ctx).Info("standard Kubernetes NetworkPolicies reconciled",
		"generation", kn.Generation, "resourceVersion", kn.ResourceVersion,
		"namespace", kn.Namespace, "name", kn.Name, "policyCount", len(objects),
		"enforcementAttested", false)
	return r.patchNetworkPolicyStatus(ctx, kn, true, nil)
}

func networkPolicyIngressOverrides(spec kubernautv1alpha2.NetworkPoliciesSpec) map[string]kubernautv1alpha2.NetworkPolicyNamedIngressOverride {
	return map[string]kubernautv1alpha2.NetworkPolicyNamedIngressOverride{
		"gateway":                      spec.Gateway,
		"apifrontend":                  spec.APIFrontend,
		"console":                      spec.Console,
		resources.ComponentDataStorage: {NetworkPolicyIngressOverride: spec.DataStorage},
		"kubernaut-agent":              {NetworkPolicyIngressOverride: spec.KubernautAgent},
	}
}

// generatedMetricsPorts derives authorization from the actual Service builders,
// including AF's custom port, and never grants ports to metrics-less components.
func generatedMetricsPorts(kn, knV2 *kubernautv1alpha2.Kubernaut) map[string]int32 {
	ports := make(map[string]int32, len(resources.ActiveComponents(kn, knV2)))
	services := append(resources.Services(kn, knV2), resources.MetricsServices(kn)...)
	for _, service := range services {
		for _, port := range service.Spec.Ports {
			if port.Name == "metrics" {
				ports[service.Spec.Selector["app"]] = port.Port
			}
		}
	}
	return ports
}

func (r *KubernautReconciler) ensureRenderedNetworkPolicies(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	objects []policy.RenderedPolicy,
) (map[string]struct{}, error) {
	desired := make(map[string]struct{}, len(objects))
	for _, rendered := range objects {
		object := rendered.Object
		desired[policyObjectKey(object)] = struct{}{}
		if err := resources.SetOwnerReference(kn, object, r.Scheme); err != nil {
			return nil, fmt.Errorf("setting NetworkPolicy owner reference on %s: %w", object.Name, err)
		}
		if err := r.ensureNetworkPolicy(ctx, object); err != nil {
			if errors.Is(err, resources.ErrOwnershipConflict) && r.Recorder != nil {
				r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, "OwnershipConflict", "Reconcile", "NetworkPolicy %s: %v", object.Name, err)
			}
			return nil, fmt.Errorf("ensuring NetworkPolicy %s: %w", object.Name, err)
		}
	}
	return desired, nil
}

func (r *KubernautReconciler) ensureNetworkPolicy(ctx context.Context, desired *networkingv1.NetworkPolicy) error {
	desiredHash := resources.SpecHash(desired)
	setHashAnnotation(desired, desiredHash)
	existing := &networkingv1.NetworkPolicy{}
	key := client.ObjectKey{Name: desired.Name, Namespace: desired.Namespace}
	if err := r.Get(ctx, key, existing); err == nil {
		return r.updateNetworkPolicy(ctx, existing, desired, desiredHash)
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("checking existing NetworkPolicy %s: %w", key, err)
	}
	if err := r.Create(ctx, desired); err == nil {
		return nil
	} else if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating NetworkPolicy %s: %w", key, err)
	}
	if err := r.ownershipReader().Get(ctx, key, existing); err != nil {
		return fmt.Errorf("getting raced NetworkPolicy %s: %w", key, err)
	}
	return r.updateNetworkPolicy(ctx, existing, desired, desiredHash)
}

func (r *KubernautReconciler) updateNetworkPolicy(ctx context.Context, existing, desired *networkingv1.NetworkPolicy, desiredHash string) error {
	if err := networkPolicyOwnershipError(existing, desired); err != nil {
		return err
	}
	if existing.Annotations[resources.AnnotationSpecHash] == desiredHash &&
		equality.Semantic.DeepEqual(existing.OwnerReferences, desired.OwnerReferences) &&
		equality.Semantic.DeepEqual(existing.Spec, desired.Spec) &&
		equality.Semantic.DeepEqual(existing.Labels, desired.Labels) {
		return nil
	}
	desired.ResourceVersion = existing.ResourceVersion
	return r.Update(ctx, desired)
}

func networkPolicyOwnershipError(existing, desired client.Object) error {
	if err := policy.OwnershipError(existing, desired); err != nil {
		return fmt.Errorf("%w: %w", resources.ErrOwnershipConflict, err)
	}
	return nil
}

func (r *KubernautReconciler) patchNetworkPolicyStatus(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, ready bool, reconcileErr error) error {
	reason := policy.ReasonNetworkPolicyReady
	message := "standard Kubernetes NetworkPolicy objects are applied; dataplane enforcement is not attested"
	if reconcileErr != nil {
		reason = policy.ReasonNetworkPolicyApplyFailed
		if errors.Is(reconcileErr, resources.ErrOwnershipConflict) {
			reason = policy.ReasonNetworkPolicyOwnershipConflict
		}
		message = reconcileErr.Error()
	}
	if err := r.patchStatus(ctx, kn, func() {
		if !ready && kn.Status.Phase == kubernautv1alpha2.PhaseRunning {
			r.setPhase(kn, kubernautv1alpha2.PhaseDegraded)
		}
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{Type: kubernautv1alpha2.ConditionNetworkPolicyReady,
			Status: conditionStatus(ready), Reason: reason, Message: message, ObservedGeneration: kn.Generation})
	}); err != nil {
		return fmt.Errorf("patching NetworkPolicy status: %w", err)
	}
	if reconcileErr != nil {
		if r.Recorder != nil {
			eventReason := "NetworkPolicyUnavailable"
			if reason == policy.ReasonNetworkPolicyOwnershipConflict {
				eventReason = policy.ReasonNetworkPolicyOwnershipConflict
			}
			r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, eventReason, "Reconcile", "%s", message)
		}
		return reconcileErr
	}
	return nil
}

func conditionStatus(ready bool) metav1.ConditionStatus {
	if ready {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

func (r *KubernautReconciler) pruneNetworkPolicies(ctx context.Context, namespace, instance string, desired map[string]struct{}) error {
	list := &networkingv1.NetworkPolicyList{}
	if err := r.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{policy.ManagedPolicyLabel: "true", policy.ManagedByLabel: "kubernaut-operator", policy.PolicyNamespaceLabel: namespace, "app.kubernetes.io/instance": instance}); err != nil {
		return fmt.Errorf("listing stale NetworkPolicies: %w", err)
	}
	for index := range list.Items {
		object := &list.Items[index]
		if _, ok := desired[policyObjectKey(object)]; ok {
			continue
		}
		if err := r.deleteObservedNetworkPolicy(ctx, object, instance); err != nil {
			return fmt.Errorf("deleting stale NetworkPolicy %s: %w", object.Name, err)
		}
	}
	return nil
}

func policyObjectKey(object client.Object) string {
	gvk := object.GetObjectKind().GroupVersionKind()
	if gvk.Group == "" || gvk.Version == "" || gvk.Kind == "" {
		gvk = networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy")
	}
	return gvk.GroupVersion().String() + "/" + gvk.Kind + "/" + object.GetNamespace() + "/" + object.GetName()
}

func (r *KubernautReconciler) reconcileMonitoringAndAlerts(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	// Use the capability-aware runtime view for provisioning as well as for
	// status. On generic Kubernetes, an unset endpoint is intentionally
	// disabled; otherwise merely installing Prometheus Operator CRDs would
	// cause OpenShift-oriented monitoring objects to be created without a
	// configured destination.
	monitoring := r.monitoringConfigView(ctx, knV2).Spec.Monitoring
	serviceMonitorsAvailable := r.hasCRD(ctx, "servicemonitors.monitoring.coreos.com")
	prometheusRulesAvailable := r.hasCRD(ctx, "prometheusrules.monitoring.coreos.com")
	if err := r.reconcilePrometheusMonitoring(ctx, kn, monitoring.Prometheus.PrometheusEnabled(), serviceMonitorsAvailable, prometheusRulesAvailable); err != nil {
		return err
	}
	if kn.Spec.GatewayEnabled() && monitoring.AlertManager.AlertManagerEnabled() {
		if amCfg := resources.GatewayAlertManagerConfig(kn); amCfg != nil && r.hasCRD(ctx, "alertmanagerconfigs.monitoring.coreos.com") {
			if err := r.ensureNamespaced(ctx, kn, amCfg); err != nil {
				return fmt.Errorf("ensuring Gateway AlertManagerConfig: %w", err)
			}
		}
	}
	return nil
}

func (r *KubernautReconciler) reconcilePrometheusMonitoring(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, prometheusEnabled, serviceMonitorsAvailable, prometheusRulesAvailable bool) error {
	if !prometheusEnabled {
		if !serviceMonitorsAvailable {
			return nil
		}
		// Cleanup is an upgrade obligation, not a provisioning side effect:
		// disabling Prometheus must still remove the operator-owned legacy
		// AuthWebhook monitor while preserving user-owned objects.
		return r.pruneLegacyAuthWebhookServiceMonitor(ctx, kn)
	}
	if !serviceMonitorsAvailable && !prometheusRulesAvailable {
		return nil
	}
	return r.deployMonitoring(ctx, kn, serviceMonitorsAvailable, prometheusRulesAvailable)
}

func (r *KubernautReconciler) deployMonitoring(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, serviceMonitorsAvailable, prometheusRulesAvailable bool) error {
	if prometheusRulesAvailable {
		for _, rule := range []*monitoringv1.PrometheusRule{
			resources.DataStoragePrometheusRule(kn),
			resources.KubernautAgentPrometheusRule(kn),
		} {
			if err := r.ensureNamespaced(ctx, kn, rule); err != nil {
				return fmt.Errorf("ensuring %s PrometheusRule: %w", rule.Name, err)
			}
		}
	}
	if !serviceMonitorsAvailable {
		return nil
	}
	componentMonitors := []*monitoringv1.ServiceMonitor{
		resources.DataStorageServiceMonitor(kn),
		resources.KubernautAgentServiceMonitor(kn),
	}
	if kn.Spec.GatewayEnabled() {
		componentMonitors = append(componentMonitors, resources.GatewayServiceMonitor(kn))
	}
	componentMonitors = append(componentMonitors,
		resources.AIAnalysisServiceMonitor(kn),
		resources.SignalProcessingServiceMonitor(kn),
		resources.RemediationOrchestratorServiceMonitor(kn),
		resources.WorkflowExecutionServiceMonitor(kn),
		resources.EffectivenessMonitorServiceMonitor(kn),
		resources.NotificationServiceMonitor(kn),
	)
	for _, sm := range componentMonitors {
		if err := r.ensureNamespaced(ctx, kn, sm); err != nil {
			return fmt.Errorf("ensuring %s ServiceMonitor: %w", sm.Name, err)
		}
	}
	if err := r.pruneLegacyAuthWebhookServiceMonitor(ctx, kn); err != nil {
		return err
	}
	return nil
}

// pruneLegacyAuthWebhookServiceMonitor removes the ServiceMonitor rendered by
// older releases even though AuthWebhook does not expose a metrics endpoint.
// Only an object controlled by this Kubernaut is eligible for deletion; a
// same-named user-owned object must remain untouched.
func (r *KubernautReconciler) pruneLegacyAuthWebhookServiceMonitor(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	const legacyName = "authwebhook-monitor"
	legacy := &monitoringv1.ServiceMonitor{}
	key := client.ObjectKey{Namespace: kn.Namespace, Name: legacyName}
	if err := r.Get(ctx, key, legacy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("getting legacy AuthWebhook ServiceMonitor: %w", err)
	}
	if err := r.deleteIfExists(ctx, kn, legacy); err != nil {
		return fmt.Errorf("deleting legacy AuthWebhook ServiceMonitor: %w", err)
	}
	return nil
}

// pruneLegacyAPIFrontendHPAs removes the operator-managed AF HPA rendered by
// releases that allowed AF to scale above one replica. The exact-name list is
// intentionally narrow: foreign HPAs, including same-target HPAs with other
// names, are administrator-owned and must remain untouched.
func (r *KubernautReconciler) pruneLegacyAPIFrontendHPAs(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	for _, name := range []string{"apifrontend-hpa"} {
		hpa := &autoscalingv2.HorizontalPodAutoscaler{}
		key := client.ObjectKey{Namespace: kn.Namespace, Name: name}
		if err := r.Get(ctx, key, hpa); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("getting legacy api frontend HPA %s: %w", name, err)
		}
		if err := r.deleteIfExists(ctx, kn, hpa); err != nil {
			return fmt.Errorf("deleting legacy api frontend HPA %s: %w", name, err)
		}
	}
	return nil
}

// deployAPIFrontendExtras reconciles API Frontend monitoring and configuration
// resources after the shared legacy-HPA cleanup has completed.
func (r *KubernautReconciler) deployAPIFrontendExtras(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	if err := r.ensureAPIFrontendMonitoring(ctx, kn); err != nil {
		return err
	}
	return nil
}

// ensureAPIFrontendMonitoring provisions the APIFrontend ServiceMonitor and
// PrometheusRule when the Prometheus Operator CRDs are installed.
func (r *KubernautReconciler) ensureAPIFrontendMonitoring(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	if !r.hasCRD(ctx, "servicemonitors.monitoring.coreos.com") {
		return nil
	}
	sm := resources.APIFrontendServiceMonitor(kn)
	if err := r.ensureNamespaced(ctx, kn, sm); err != nil {
		return fmt.Errorf("ensuring AF ServiceMonitor: %w", err)
	}
	pr := resources.APIFrontendPrometheusRule(kn)
	if err := r.ensureNamespaced(ctx, kn, pr); err != nil {
		return fmt.Errorf("ensuring AF PrometheusRule: %w", err)
	}
	return nil
}

// ---------- Phase: Running ----------

func (r *KubernautReconciler) phaseRunning(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Update per-service status from Deployment readiness.
	var serviceStatuses []kubernautv1alpha2.ServiceStatus
	allReady := true
	for _, component := range resources.ActiveComponents(kn, knV2) {
		dep := &appsv1.Deployment{}
		err := r.Get(ctx, types.NamespacedName{
			Name:      resources.DeploymentName(component),
			Namespace: kn.Namespace,
		}, dep)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
			serviceStatuses = append(serviceStatuses, kubernautv1alpha2.ServiceStatus{
				Name: component, Ready: false,
			})
			allReady = false
			continue
		}

		desired := ptr.Deref(dep.Spec.Replicas, 1)
		ready := dep.Status.ReadyReplicas >= desired
		if !ready {
			allReady = false
		}
		serviceStatuses = append(serviceStatuses, kubernautv1alpha2.ServiceStatus{
			Name:            component,
			Ready:           ready,
			ReadyReplicas:   dep.Status.ReadyReplicas,
			DesiredReplicas: desired,
		})
	}

	if !meta.IsStatusConditionTrue(kn.Status.Conditions, kubernautv1alpha2.ConditionNetworkPolicyReady) {
		allReady = false
	}
	finalStatuses := serviceStatuses
	finalAllReady := allReady

	ansibleCond := r.validateAnsibleConfig(ctx, kn)
	amAuthCond := r.validateAlertManagerAuthConfig(ctx, kn)

	if err := r.patchStatus(ctx, kn, func() {
		kn.Status.Services = finalStatuses
		if finalAllReady {
			r.setPhase(kn, kubernautv1alpha2.PhaseRunning)
		} else {
			r.setPhase(kn, kubernautv1alpha2.PhaseDegraded)
		}
		meta.SetStatusCondition(&kn.Status.Conditions, ansibleCond)
		meta.SetStatusCondition(&kn.Status.Conditions, amAuthCond)
	}); err != nil {
		return ctrl.Result{}, err
	}

	if ansibleCond.Status == metav1.ConditionFalse {
		r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, "AnsibleConfigInvalid", "Reconcile",
			"%s: %s", ansibleCond.Reason, ansibleCond.Message)
	}
	if amAuthCond.Status == metav1.ConditionFalse {
		r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, "AlertManagerAuthNotConfigured", "Reconcile",
			"%s: %s", amAuthCond.Reason, amAuthCond.Message)
	}

	log.Info("reconciliation complete", "phase", kn.Status.Phase)

	if !finalAllReady {
		return ctrl.Result{RequeueAfter: requeueDegraded}, nil
	}

	return ctrl.Result{RequeueAfter: requeueRunning}, nil
}

// ---------- Deletion ----------

func (r *KubernautReconciler) reconcileDelete(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) (ctrl.Result, error) {
	logf.FromContext(ctx).Info("reconciling deletion")

	if controllerutil.ContainsFinalizer(kn, kubernautv1alpha2.FinalizerName) {
		if result, err, retry := r.runFinalizerCleanup(ctx, kn, knV2); retry {
			return result, err
		}
	}

	return ctrl.Result{}, nil
}

// runFinalizerCleanup deletes cluster-scoped resources and removes the
// finalizer once cleanup succeeds. Cleanup failures retain the finalizer and
// return an error so Kubernetes retries instead of orphaning resources.
// retry is true when the caller should return immediately with (result, err)
// to requeue and try again later.
func (r *KubernautReconciler) runFinalizerCleanup(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) (result ctrl.Result, err error, retry bool) {
	log := logf.FromContext(ctx)

	if err := r.deleteClusterScopedResources(ctx, kn, knV2); err != nil {
		r.Recorder.Eventf(kn, nil, corev1.EventTypeWarning, "CleanupFailed", "Reconcile",
			"cleanup failed; retaining finalizer and retrying: %v", err)
		log.Error(err, "cleanup failed, retaining finalizer and retrying")
		return ctrl.Result{RequeueAfter: requeueError}, err, true
	}

	// Write the v1alpha2 object directly so the finalizer update preserves the
	// complete storage representation, including Fleet fields.
	controllerutil.RemoveFinalizer(knV2, kubernautv1alpha2.FinalizerName)
	if err := r.Update(ctx, knV2); err != nil {
		log.Error(err, "failed to remove cleanup finalizer")
		return ctrl.Result{}, err, true
	}
	r.Recorder.Eventf(kn, nil, corev1.EventTypeNormal, "CleanupComplete", "Reconcile", "Cluster-scoped resources cleaned up")
	log.Info("cleanup finalizer removed", "cleanupOutcome", "Complete")
	return ctrl.Result{}, nil, false
}

// NOTE: CRDs installed during migration are intentionally NOT deleted here.
// They are cluster-scoped and potentially shared across namespaces; removing
// them would destroy all CRs of those types cluster-wide.
func (r *KubernautReconciler) deleteClusterScopedResources(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) error {
	log := logf.FromContext(ctx)
	errs := make([]error, 0, 4)
	errs = append(errs, r.deleteRBACResources(ctx, kn, knV2)...)
	errs = append(errs, r.deleteWebhookResources(ctx, kn)...)
	errs = append(errs, r.deleteWorkflowResources(ctx, kn)...)
	errs = append(errs, r.deleteNetworkPolicies(ctx, kn.Namespace, kn.Name)...)

	if len(errs) > 0 {
		return fmt.Errorf("cluster-scoped cleanup: %w", errors.Join(errs...))
	}

	log.Info("cluster-scoped resources cleaned up")
	return nil
}

func (r *KubernautReconciler) deleteNetworkPolicies(ctx context.Context, namespace, instance string) []error {
	list := &networkingv1.NetworkPolicyList{}
	if err := r.List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{
		policy.ManagedPolicyLabel: "true", policy.ManagedByLabel: "kubernaut-operator",
		policy.PolicyNamespaceLabel: namespace, "app.kubernetes.io/instance": instance,
	}); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return []error{fmt.Errorf("listing NetworkPolicies: %w", err)}
	}
	var errs []error
	for index := range list.Items {
		object := &list.Items[index]
		if err := r.deleteObservedNetworkPolicy(ctx, object, instance); err != nil {
			errs = append(errs, fmt.Errorf("deleting NetworkPolicy %s: %w", object.Name, err))
		}
	}
	return errs
}

// deleteRBACResources removes all cluster-scoped RBAC: ClusterRoles, CRBs,
// AWX RBAC, and monitoring RBAC. Always attempts all resources regardless
// of current feature-flag state.
func (r *KubernautReconciler) deleteRBACResources(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, knV2 *kubernautv1alpha2.Kubernaut) []error {
	errs := make([]error, 0, 5)
	errs = append(errs, r.deleteCoreClusterRBAC(ctx, kn)...)
	errs = append(errs, r.deleteAnsibleClusterRBAC(ctx, kn)...)
	errs = append(errs, r.deleteMonitoringClusterRBAC(ctx, kn)...)
	errs = append(errs, r.deleteAdditionalComponentRBAC(ctx, kn)...)
	errs = append(errs, r.deleteMCPGatewayNamespaceRBAC(ctx, kn, knV2)...)
	return errs
}

// deleteCoreClusterRBAC removes every ClusterRole/ClusterRoleBinding this
// instance could ever have produced via resources.ClusterRoles()/
// ClusterRoleBindings() (#341), by label rather than by recomputing the
// current spec's desired list -- the instance is being deleted, so nothing
// computed from its current spec should survive, including objects a prior
// (now-changed) spec state left behind and that ClusterRoles()/
// ClusterRoleBindings() would no longer even enumerate (e.g. FMC's
// cluster-scoped-mode pair after a namespace retrofit).
func (r *KubernautReconciler) deleteCoreClusterRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) []error {
	return r.pruneOrphanedCoreClusterRBAC(ctx, kn, nil, nil)
}

// deleteAnsibleClusterRBAC removes the AWX ClusterRole/ClusterRoleBinding.
func (r *KubernautReconciler) deleteAnsibleClusterRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) []error {
	var errs []error
	cr, crb := resources.AnsibleRBAC(kn)
	if err := r.deleteIfExists(ctx, kn, cr); err != nil {
		errs = append(errs, fmt.Errorf("deleting AWX ClusterRole: %w", err))
	}
	if err := r.deleteIfExists(ctx, kn, crb); err != nil {
		errs = append(errs, fmt.Errorf("deleting AWX CRB: %w", err))
	}
	return errs
}

// deleteMonitoringClusterRBAC removes monitoring ClusterRoleBindings and
// ClusterRoles.
func (r *KubernautReconciler) deleteMonitoringClusterRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) []error {
	var errs []error
	for _, name := range resources.MonitoringCRBNames(kn) {
		monCRB := &rbacv1.ClusterRoleBinding{}
		monCRB.Name = name
		if err := r.deleteIfExists(ctx, kn, monCRB); err != nil {
			errs = append(errs, fmt.Errorf("deleting monitoring CRB %s: %w", name, err))
		}
	}
	for _, name := range resources.MonitoringClusterRoleNames(kn) {
		monCR := &rbacv1.ClusterRole{}
		monCR.Name = name
		if err := r.deleteIfExists(ctx, kn, monCR); err != nil {
			errs = append(errs, fmt.Errorf("deleting monitoring ClusterRole %s: %w", name, err))
		}
	}
	return errs
}

// deleteAdditionalComponentRBAC removes every additional-component
// ClusterRoleBinding (KA/Gateway/EM, #277) via the generic label-selector
// prune, and sweeps the six retired pre-v1.6 persona ClusterRoles
// (RetiredToolClusterRoleNames) so an upgrading pre-GA cluster does not
// keep the retired tool sets after deleting its instance. The former
// user-facing CRB deletes are gone with the roles-only model (#682/#684):
// the operator never rendered those bindings on this code path anymore,
// and stale pre-v1.6 CRBs are removed manually per DD-682 (documented in
// the installation guide).
func (r *KubernautReconciler) deleteAdditionalComponentRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) []error {
	errs := r.pruneOrphanedAdditionalComponentRBAC(ctx, kn, nil)

	for _, name := range resources.RetiredToolClusterRoleNames(kn) {
		retiredCR := &rbacv1.ClusterRole{}
		retiredCR.Name = name
		if err := r.deleteIfExists(ctx, kn, retiredCR); err != nil {
			errs = append(errs, fmt.Errorf("deleting retired persona ClusterRole %s: %w", name, err))
		}
	}

	return errs
}

// deleteMCPGatewayNamespaceRBAC removes every namespaced Role/RoleBinding
// used for MCP Gateway authorization, via the unconditional form of the
// (namespace, name)-keyed prune (#354). Deliberately does not recompute
// resources.MCPGatewayNamespaceRBAC(kn, knV2) from the CR's current spec:
// that would only find/delete whatever namespace the last-set
// MCP Gateway namespace value resolves to, missing any namespace an earlier,
// never-reconciled spec change pointed at -- the label-selector list below
// catches those regardless of what the spec says at delete time.
func (r *KubernautReconciler) deleteMCPGatewayNamespaceRBAC(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, _ *kubernautv1alpha2.Kubernaut) []error {
	return r.pruneOrphanedMCPGatewayNamespaceRBAC(ctx, kn, nil, nil)
}

// deleteWebhookResources removes MutatingWebhookConfiguration and
// ValidatingWebhookConfiguration.
func (r *KubernautReconciler) deleteWebhookResources(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) []error {
	var errs []error
	mwc := resources.MutatingWebhookConfiguration(kn)
	if err := r.deleteIfExists(ctx, kn, mwc); err != nil {
		errs = append(errs, fmt.Errorf("deleting MutatingWebhookConfiguration: %w", err))
	}
	vwc := resources.ValidatingWebhookConfiguration(kn)
	if err := r.deleteIfExists(ctx, kn, vwc); err != nil {
		errs = append(errs, fmt.Errorf("deleting ValidatingWebhookConfiguration: %w", err))
	}
	return errs
}

// deleteWorkflowResources removes workflow namespace roles/bindings, the
// workflow runner SA, and the workflow namespace itself (if operator-managed).
func (r *KubernautReconciler) deleteWorkflowResources(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) []error {
	var errs []error

	wfRoles, wfRBs := resources.WorkflowNamespaceRBAC(kn)
	for _, role := range wfRoles {
		if err := r.deleteIfExists(ctx, kn, role); err != nil {
			errs = append(errs, fmt.Errorf("deleting wf role %s: %w", role.Name, err))
		}
	}
	for _, rb := range wfRBs {
		if err := r.deleteIfExists(ctx, kn, rb); err != nil {
			errs = append(errs, fmt.Errorf("deleting wf rb %s: %w", rb.Name, err))
		}
	}

	wfRunnerSA := resources.WorkflowRunnerServiceAccount(kn)
	if err := r.deleteIfExists(ctx, kn, wfRunnerSA); err != nil {
		errs = append(errs, fmt.Errorf("deleting workflow runner SA: %w", err))
	}

	// #514: ownership of a namespace never delegates ownership of its contents.
	// Provisioning-owned workflow artifacts are outside the operator's cleanup
	// contract; see docs/design/ISSUE-514-OWNERSHIP-CONTRACT.md. The CR namespace
	// is likewise never deleted, preserving DB/Valkey and administrator inputs.
	logf.FromContext(ctx).Info("workflow namespace retained for provisioning-owned content",
		"kind", "Namespace", "name", resources.WorkflowNamespace(kn).Name,
		"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)

	return errs
}

// ---------- Helpers ----------

// phaseOrder defines the linear progression of reconciliation phases.
// setPhase only allows forward transitions (or error) to prevent the
// status.phase from regressing on subsequent reconcile loops.
var phaseOrder = map[kubernautv1alpha2.KubernautPhase]int{
	"":                                0,
	kubernautv1alpha2.PhaseValidating: 1,
	kubernautv1alpha2.PhaseMigrating:  2,
	kubernautv1alpha2.PhaseDeploying:  3,
	kubernautv1alpha2.PhaseRunning:    4,
	kubernautv1alpha2.PhaseDegraded:   4,
	kubernautv1alpha2.PhaseError:      -1,
}

func (r *KubernautReconciler) setPhase(kn *kubernautv1alpha2.Kubernaut, phase kubernautv1alpha2.KubernautPhase) {
	if phase == kubernautv1alpha2.PhaseError {
		kn.Status.Phase = phase
		return
	}
	cur := phaseOrder[kn.Status.Phase]
	next := phaseOrder[phase]
	if next >= cur {
		kn.Status.Phase = phase
	}
}

// patchStatus applies status mutations via a server-side merge patch,
// avoiding resourceVersion conflicts that plague Status().Update().
// Mutations are applied to a copy so that kn's in-memory state is only
// updated when the API call succeeds; a failed Patch does not leave kn
// in a divergent state.
func (r *KubernautReconciler) patchStatus(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, mutate func()) error {
	patched := kn.DeepCopy()
	mutate()

	if err := r.Status().Patch(ctx, kn, client.MergeFrom(patched)); err != nil {
		*kn = *patched
		logf.FromContext(ctx).Error(err, "failed to patch reconciliation status", "namespace", kn.Namespace,
			"name", kn.Name, "generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		return err
	}
	if patched.Status.Phase != kn.Status.Phase {
		logf.FromContext(ctx).Info("reconciliation phase transitioned",
			"oldPhase", patched.Status.Phase, "newPhase", kn.Status.Phase,
			"namespace", kn.Namespace, "name", kn.Name, "uid", kn.UID,
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
	}
	return nil
}

func (r *KubernautReconciler) validateSecret(ctx context.Context, namespace, name string, requiredKeys []string) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret); err != nil {
		return fmt.Errorf("secret %q not found: %w", name, err)
	}
	for _, key := range requiredKeys {
		if _, ok := secret.Data[key]; !ok {
			return fmt.Errorf("secret %q is missing required key %q", name, key)
		}
	}
	return nil
}

// ensureDataStorageAuditHashKey provisions or validates the mandatory audit
// HMAC key before migration or workload creation. The generated key is
// intentionally create-only: replacing it would make existing HMAC records
// unverifiable. The state ConfigMap records only non-secret identity so a lost
// initialized Secret fails closed instead of being regenerated.
func (r *KubernautReconciler) ensureDataStorageAuditHashKey(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	ref := resources.DataStorageAuditHashKeyReferenceFor(kn)
	if err := resources.ValidateDataStorageAuditHashKeyReference(ref); err != nil {
		return err
	}
	state, exists, err := r.auditHashKeyState(ctx, kn.Namespace)
	if err != nil {
		return err
	}
	if exists {
		return r.reconcileExistingAuditHashKeyState(ctx, kn, state, ref)
	}
	return r.initializeNewAuditHashKey(ctx, kn, ref)
}

func (r *KubernautReconciler) reconcileExistingAuditHashKeyState(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	state *corev1.ConfigMap,
	ref resources.DataStorageAuditHashKeyReference,
) error {
	if err := resources.ResourceOwnershipError(kn, state, false); err != nil {
		return fmt.Errorf("audit HMAC state configmap ownership conflict: %w", err)
	}
	if err := validateAuditHashKeyIdentity(state, ref); err != nil {
		if !canCorrectPendingBYOIdentity(state, ref) {
			return err
		}
		state = resources.DataStorageAuditHashKeyStateConfigMap(kn, ref)
		state.Data[resources.DataStorageAuditHashKeyStatePhaseKey] = resources.DataStorageAuditHashKeyStateProvisioning
		if err := r.ensureUnowned(ctx, kn, state); err != nil {
			return err
		}
	}
	if state.Data[resources.DataStorageAuditHashKeyStatePhaseKey] == resources.DataStorageAuditHashKeyStateProvisioning &&
		state.Data["keyFingerprint"] == "" {
		return r.initializeAuditHashKey(ctx, kn, ref)
	}
	if err := validateAuditHashKeyState(state, ref); err != nil {
		return err
	}
	return r.validateEffectiveAuditHashKeySecret(ctx, kn, ref, state.Data["keyFingerprint"])
}

func canCorrectPendingBYOIdentity(state *corev1.ConfigMap, ref resources.DataStorageAuditHashKeyReference) bool {
	return state.Data[resources.DataStorageAuditHashKeyStatePhaseKey] == resources.DataStorageAuditHashKeyStateProvisioning &&
		state.Data["keyFingerprint"] == "" &&
		!ref.Generated && state.Data["source"] == resources.DataStorageAuditHashKeySourceExisting
}

func (r *KubernautReconciler) initializeNewAuditHashKey(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, ref resources.DataStorageAuditHashKeyReference) error {
	if ref.Generated {
		existing := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: ref.SecretName}, existing); err == nil {
			return fmt.Errorf("generated audit HMAC secret %q already exists before its state marker; refusing adoption", ref.SecretName)
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("reading audit HMAC secret %q: %w", ref.SecretName, err)
		}
	}
	state := resources.DataStorageAuditHashKeyStateConfigMap(kn, ref)
	state.Data[resources.DataStorageAuditHashKeyStatePhaseKey] = resources.DataStorageAuditHashKeyStateProvisioning
	if err := r.ensureUnowned(ctx, kn, state); err != nil {
		return err
	}
	return r.initializeAuditHashKey(ctx, kn, ref)
}

func (r *KubernautReconciler) auditHashKeyState(ctx context.Context, namespace string) (*corev1.ConfigMap, bool, error) {
	state := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: resources.DataStorageAuditHashKeyStateConfigMapName}, state)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading audit HMAC state ConfigMap: %w", err)
	}
	return state, true, nil
}

func (r *KubernautReconciler) initializeAuditHashKey(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, ref resources.DataStorageAuditHashKeyReference) error {
	secret, err := r.createOrGetAuditHashKeySecret(ctx, kn, ref)
	if err != nil {
		return err
	}
	if err := resources.ValidateDataStorageAuditHashKeySecret(secret, ref.SecretKey); err != nil {
		return err
	}
	fingerprint, err := dataStorageAuditHashKeyFingerprint(secret, ref.SecretKey)
	if err != nil {
		return err
	}
	state := resources.DataStorageAuditHashKeyStateConfigMap(kn, ref)
	state.Data[resources.DataStorageAuditHashKeyStatePhaseKey] = resources.DataStorageAuditHashKeyStateReady
	state.Data["keyFingerprint"] = fingerprint
	return r.ensureUnowned(ctx, kn, state)
}

func (r *KubernautReconciler) createOrGetAuditHashKeySecret(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, ref resources.DataStorageAuditHashKeyReference) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	secretKey := client.ObjectKey{Namespace: kn.Namespace, Name: ref.SecretName}
	if err := r.Get(ctx, secretKey, secret); err == nil {
		if ref.Generated && !operatorGeneratedAuditHashKeySecret(secret) {
			return nil, fmt.Errorf("generated audit HMAC secret %q is not an operator-generated secret", ref.SecretName)
		}
		return secret, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("reading audit HMAC secret %q: %w", ref.SecretName, err)
	}
	if !ref.Generated {
		return nil, fmt.Errorf("administrator-managed audit HMAC secret %q not found", ref.SecretName)
	}
	generated, err := newGeneratedAuditHashKeySecret(kn, ref)
	if err != nil {
		return nil, err
	}
	if err := r.Create(ctx, generated); err == nil {
		logf.FromContext(ctx).Info("audit HMAC secret created",
			"kind", "Secret", "namespace", generated.Namespace, "name", generated.Name,
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		return generated, nil
	} else {
		return nil, fmt.Errorf("creating generated audit HMAC secret: %w", err)
	}
}

func (r *KubernautReconciler) validateEffectiveAuditHashKeySecret(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	ref resources.DataStorageAuditHashKeyReference,
	expectedFingerprint string,
) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: ref.SecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) && expectedFingerprint != "" {
			return fmt.Errorf("initialized audit HMAC secret %q is missing; restore it instead of generating a replacement", ref.SecretName)
		}
		return fmt.Errorf("reading audit HMAC secret %q: %w", ref.SecretName, err)
	}
	if !secret.DeletionTimestamp.IsZero() {
		return fmt.Errorf("audit HMAC secret %q is terminating", ref.SecretName)
	}
	if ref.Generated && !operatorGeneratedAuditHashKeySecret(secret) {
		return fmt.Errorf("audit HMAC secret %q is not an operator-generated secret", ref.SecretName)
	}
	if err := resources.ValidateDataStorageAuditHashKeySecret(secret, ref.SecretKey); err != nil {
		return err
	}
	fingerprint, err := dataStorageAuditHashKeyFingerprint(secret, ref.SecretKey)
	if err != nil {
		return err
	}
	if expectedFingerprint != "" && fingerprint != expectedFingerprint {
		return fmt.Errorf("audit HMAC secret %q fingerprint changed after initialization", ref.SecretName)
	}
	return nil
}

func validateAuditHashKeyState(state *corev1.ConfigMap, ref resources.DataStorageAuditHashKeyReference) error {
	if state == nil || !state.DeletionTimestamp.IsZero() || !containsAuditHashKeyFinalizer(state.Finalizers) {
		return fmt.Errorf("audit HMAC state configmap is not protected from deletion")
	}
	if err := validateAuditHashKeyIdentity(state, ref); err != nil {
		return err
	}
	data := state.Data
	if data[resources.DataStorageAuditHashKeyStatePhaseKey] != resources.DataStorageAuditHashKeyStateReady {
		return fmt.Errorf("audit HMAC state configmap is not committed")
	}
	if data["keyFingerprint"] == "" {
		return fmt.Errorf("audit HMAC secret fingerprint is missing from state")
	}
	return nil
}

func validateAuditHashKeyIdentity(state *corev1.ConfigMap, ref resources.DataStorageAuditHashKeyReference) error {
	if state == nil {
		return fmt.Errorf("audit HMAC state configmap is nil")
	}
	data := state.Data
	if data["secretName"] != ref.SecretName || data["secretKey"] != ref.SecretKey {
		return fmt.Errorf("audit HMAC secret identity cannot change after initialization")
	}
	wantSource := resources.DataStorageAuditHashKeySourceExisting
	if ref.Generated {
		wantSource = resources.DataStorageAuditHashKeySourceGenerated
	}
	if data["source"] != wantSource {
		return fmt.Errorf("audit HMAC secret source cannot change after initialization")
	}
	return nil
}

func containsAuditHashKeyFinalizer(finalizers []string) bool {
	for _, finalizer := range finalizers {
		if finalizer == resources.DataStorageAuditHashKeyFinalizer {
			return true
		}
	}
	return false
}

func operatorGeneratedAuditHashKeySecret(secret *corev1.Secret) bool {
	if secret == nil || !secret.DeletionTimestamp.IsZero() || secret.Immutable == nil || !*secret.Immutable {
		return false
	}
	if secret.Annotations[resources.DataStorageAuditHashKeyManagedAnnotation] != "true" ||
		secret.Annotations[resources.DataStorageAuditHashKeySourceAnnotation] != resources.DataStorageAuditHashKeySourceGenerated {
		return false
	}
	return containsAuditHashKeyFinalizer(secret.Finalizers)
}

type precreatedReferenceKind string

const (
	precreatedConfigMapReference precreatedReferenceKind = "ConfigMap"
	precreatedSecretReference    precreatedReferenceKind = "Secret"
)

type precreatedReference struct {
	kind          precreatedReferenceKind
	path          string
	name          string
	requiredKeys  []string
	pemKeys       []string
	jsonKeys      []string
	noNewlineKeys []string
}

// validatePrecreatedConfiguration verifies administrator/GitOps-owned inputs
// before migration or workload creation. It only reads referenced objects; the
// operator never adds ownership metadata to, updates, or deletes them.
func (r *KubernautReconciler) validatePrecreatedConfiguration(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	knV2 *kubernautv1alpha2.Kubernaut,
) error {
	references, referenceErrs := precreatedConfigurationReferences(knV2)
	validationErrs := make([]error, 0, len(referenceErrs)+len(references))
	validationErrs = append(validationErrs, referenceErrs...)
	for _, reference := range references {
		if err := r.validatePrecreatedReference(ctx, kn.Namespace, reference); err != nil {
			validationErrs = append(validationErrs, err)
		}
	}
	if len(validationErrs) == 0 {
		return nil
	}

	messages := make([]string, 0, len(validationErrs))
	for _, validationErr := range validationErrs {
		messages = append(messages, validationErr.Error())
	}
	return fmt.Errorf("pre-created configuration validation failed: %s", strings.Join(messages, "; "))
}

func (r *KubernautReconciler) validatePrecreatedReference(
	ctx context.Context, namespace string, reference precreatedReference,
) error {
	objectKey := client.ObjectKey{Namespace: namespace, Name: reference.name}
	switch reference.kind {
	case precreatedConfigMapReference:
		configMap := &corev1.ConfigMap{}
		if err := r.Get(ctx, objectKey, configMap); err != nil {
			return fmt.Errorf("%s: ConfigMap %q could not be read: %w", reference.path, reference.name, err)
		}
		return validatePrecreatedConfigMapKeys(configMap, reference)
	case precreatedSecretReference:
		secret := &corev1.Secret{}
		if err := r.Get(ctx, objectKey, secret); err != nil {
			return fmt.Errorf("%s: Secret %q could not be read: %w", reference.path, reference.name, err)
		}
		return validatePrecreatedSecretKeys(secret, reference)
	default:
		return fmt.Errorf("%s: unsupported pre-created reference kind %q", reference.path, reference.kind)
	}
}

func validatePrecreatedConfigMapKeys(configMap *corev1.ConfigMap, reference precreatedReference) error {
	for _, key := range reference.requiredKeys {
		var value []byte
		if stringValue, ok := configMap.Data[key]; ok {
			if stringValue == "" {
				return fmt.Errorf("%s: ConfigMap %q key %q is empty", reference.path, reference.name, key)
			}
			value = []byte(stringValue)
		} else if binaryValue, ok := configMap.BinaryData[key]; ok {
			if len(binaryValue) == 0 {
				return fmt.Errorf("%s: ConfigMap %q key %q is empty", reference.path, reference.name, key)
			}
			value = binaryValue
		} else {
			return fmt.Errorf("%s: ConfigMap %q is missing required key %q", reference.path, reference.name, key)
		}
		if err := validatePrecreatedConfigMapValue(reference, key, value); err != nil {
			return err
		}
	}
	return nil
}

func validatePrecreatedConfigMapValue(reference precreatedReference, key string, value []byte) error {
	trimmed := bytes.TrimSpace(value)
	switch key {
	case "approval.rego", "policy.rego":
		for _, line := range strings.Split(string(trimmed), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "package ") {
				return nil
			}
		}
		return fmt.Errorf("%s: ConfigMap %q key %q must contain a Rego package declaration", reference.path, reference.name, key)
	case "llm-runtime.yaml", "proactive-signal-mappings.yaml", "routing.yaml":
		var document map[string]json.RawMessage
		if err := sigsyaml.Unmarshal(trimmed, &document); err != nil {
			return fmt.Errorf("%s: ConfigMap %q key %q contains invalid YAML: %w", reference.path, reference.name, key, err)
		}
		if len(document) == 0 {
			return fmt.Errorf("%s: ConfigMap %q key %q must contain a YAML object", reference.path, reference.name, key)
		}
	}
	return nil
}

func validatePrecreatedSecretKeys(secret *corev1.Secret, reference precreatedReference) error {
	values := make(map[string][]byte, len(reference.requiredKeys))
	for _, key := range reference.requiredKeys {
		value, ok := secret.Data[key]
		if !ok {
			return fmt.Errorf("%s: Secret %q is missing required key %q", reference.path, reference.name, key)
		}
		if len(value) == 0 {
			return fmt.Errorf("%s: Secret %q key %q is empty", reference.path, reference.name, key)
		}
		values[key] = value
	}
	for _, key := range reference.noNewlineKeys {
		if strings.ContainsAny(string(values[key]), "\r\n") {
			return fmt.Errorf("%s: secret %q key %q must not contain newlines", reference.path, reference.name, key)
		}
	}
	if err := validatePrecreatedSecretPEMKeys(values, reference); err != nil {
		return err
	}
	for _, key := range reference.jsonKeys {
		value, ok := values[key]
		if ok && !json.Valid(value) {
			return fmt.Errorf("%s: Secret %q key %q contains invalid JSON", reference.path, reference.name, key)
		}
	}
	if cert, certOK := values[corev1.TLSCertKey]; certOK {
		key, keyOK := values[corev1.TLSPrivateKeyKey]
		if keyOK {
			if _, err := cryptotls.X509KeyPair(cert, key); err != nil {
				return fmt.Errorf("%s: Secret %q contains an invalid TLS certificate/key pair: %w", reference.path, reference.name, err)
			}
		}
	}
	return nil
}

func validatePrecreatedSecretPEMKeys(values map[string][]byte, reference precreatedReference) error {
	for _, key := range reference.pemKeys {
		value := values[key]
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(value) {
			return fmt.Errorf("%s: Secret %q key %q does not contain valid CA PEM", reference.path, reference.name, key)
		}
	}
	return nil
}

type precreatedReferenceCollector struct {
	references []precreatedReference
	errs       []error
	seen       map[string]struct{}
}

func newPrecreatedReferenceCollector() *precreatedReferenceCollector {
	return &precreatedReferenceCollector{
		references: make([]precreatedReference, 0, 24),
		errs:       make([]error, 0, 4),
		seen:       make(map[string]struct{}, 24),
	}
}

func (c *precreatedReferenceCollector) add(kind precreatedReferenceKind, path, name string, requiredKeys ...string) {
	if name == "" {
		c.errs = append(c.errs, fmt.Errorf("%s: name must be set", path))
		return
	}
	identity := fmt.Sprintf("%s/%s/%s", kind, name, strings.Join(requiredKeys, "\x00"))
	if _, ok := c.seen[identity]; ok {
		return
	}
	c.seen[identity] = struct{}{}
	c.references = append(c.references, precreatedReference{
		kind:         kind,
		path:         path,
		name:         name,
		requiredKeys: append([]string(nil), requiredKeys...),
	})
}

func (c *precreatedReferenceCollector) addError(err error) {
	c.errs = append(c.errs, err)
}

func (c *precreatedReferenceCollector) addPEMSecretReference(path, name, key string) {
	c.add(precreatedSecretReference, path, name, key)
	for i := range c.references {
		reference := &c.references[i]
		if reference.kind != precreatedSecretReference || reference.name != name || len(reference.requiredKeys) != 1 || reference.requiredKeys[0] != key {
			continue
		}
		if !slices.Contains(reference.pemKeys, key) {
			reference.pemKeys = append(reference.pemKeys, key)
		}
		return
	}
}

// addNoNewlineSecretKeys marks Secret values that must remain single-line
// before they are substituted into a YAML scalar.
func (c *precreatedReferenceCollector) addNoNewlineSecretKeys(path, name string, keys ...string) {
	for i := range c.references {
		reference := &c.references[i]
		if reference.kind != precreatedSecretReference || reference.path != path || reference.name != name {
			continue
		}
		for _, key := range keys {
			if !slices.Contains(reference.noNewlineKeys, key) {
				reference.noNewlineKeys = append(reference.noNewlineKeys, key)
			}
		}
		return
	}
}

// addJSONSecretReference registers a Secret key whose content must be valid JSON.
func (c *precreatedReferenceCollector) addJSONSecretReference(path, name, key string) {
	c.add(precreatedSecretReference, path, name, key)
	for i := range c.references {
		reference := &c.references[i]
		if reference.kind != precreatedSecretReference || reference.name != name || len(reference.requiredKeys) != 1 || reference.requiredKeys[0] != key {
			continue
		}
		if !slices.Contains(reference.jsonKeys, key) {
			reference.jsonKeys = append(reference.jsonKeys, key)
		}
		return
	}
}

func appendPrecreatedOptionalReferences(c *precreatedReferenceCollector, kn *kubernautv1alpha2.Kubernaut) {
	appendPrecreatedConfigMapReferences(c, kn)
	appendPrecreatedFeatureSecretReferences(c, kn)
	appendPrecreatedLLMReferences(c, kn)
	appendPrecreatedFleetReferences(c, kn)
}

// appendPrecreatedConfigMapReferences collects ConfigMap references that
// users explicitly provide for optional operator-managed integrations.
func appendPrecreatedConfigMapReferences(c *precreatedReferenceCollector, kn *kubernautv1alpha2.Kubernaut) {
	if name := kn.Spec.KubernautAgent.RuntimeConfigMapName; name != "" {
		c.add(precreatedConfigMapReference, "spec.kubernautAgent.runtimeConfigMapName", name, "llm-runtime.yaml")
	}
	if ref := kn.Spec.Notification.Routing; ref != nil {
		c.add(precreatedConfigMapReference, "spec.notification.routing.configMapName",
			ref.ConfigMapName, "routing.yaml")
	}
}

func appendPrecreatedFeatureSecretReferences(c *precreatedReferenceCollector, kn *kubernautv1alpha2.Kubernaut) {
	for index, credential := range kn.Spec.Notification.Credentials {
		path := fmt.Sprintf("spec.notification.credentials[%d].secretRef", index)
		c.add(precreatedSecretReference, path, credential.SecretRef.Name, credential.SecretRef.Key)
	}
	appendPrecreatedConsoleSecret(c, kn)
	appendPrecreatedValkeyTLSSecrets(c, kn)
}

func appendPrecreatedConsoleSecret(c *precreatedReferenceCollector, kn *kubernautv1alpha2.Kubernaut) {
	if !kn.Spec.ConsoleEnabled() {
		return
	}
	c.add(precreatedSecretReference, "spec.console.auth.secretName", kn.Spec.Console.Auth.SecretName,
		"client-id", "client-secret", "cookie-secret")
	c.addNoNewlineSecretKeys("spec.console.auth.secretName", kn.Spec.Console.Auth.SecretName,
		"client-id", "client-secret")
}

func appendPrecreatedValkeyTLSSecrets(c *precreatedReferenceCollector, kn *kubernautv1alpha2.Kubernaut) {
	if !kn.Spec.Valkey.ValkeyTLSEnabled() {
		return
	}
	if name := kn.Spec.Valkey.TLS.CASecretName; name != "" {
		c.addPEMSecretReference("spec.valkey.tls.caSecretName", name, "ca.crt")
	}
	if name := kn.Spec.Valkey.TLS.ClientCertSecretName; name != "" {
		c.add(precreatedSecretReference, "spec.valkey.tls.clientCertSecretName", name,
			corev1.TLSCertKey, corev1.TLSPrivateKeyKey)
	}
}

func appendPrecreatedLLMReferences(c *precreatedReferenceCollector, kn *kubernautv1alpha2.Kubernaut) {
	appendPrecreatedLLMProfileReference(c, kn, resources.EffectiveInvestigationLLMProfileRef(kn))
	appendPrecreatedLLMProfileReference(c, kn, resources.EffectiveWorkflowDiscoveryLLMProfileRef(kn))
	if kn.Spec.KubernautAgent.AlignmentCheck.Enabled {
		appendPrecreatedLLMProfileReference(c, kn, resources.EffectiveAlignmentCheckLLMProfileRef(kn))
	}
	if !kn.Spec.APIFrontendEnabled() {
		return
	}
	appendPrecreatedLLMProfileReference(c, kn, resources.AFLLMProfileRef(kn))
	severityTriage := kn.Spec.APIFrontend.SeverityTriage
	if severityTriage != nil && severityTriage.LLMTriageEnabled() && severityTriage.LLMProfileRef != "" {
		appendPrecreatedLLMProfileReference(c, kn, severityTriage.LLMProfileRef)
	}
}

func appendPrecreatedLLMProfileReference(c *precreatedReferenceCollector, kn *kubernautv1alpha2.Kubernaut, profileRef string) {
	if profileRef == "" {
		return
	}
	profile, ok := resources.ResolveLLMProfile(kn, profileRef)
	if !ok {
		return
	}
	profilePath := fmt.Sprintf("spec.llmProfiles[%q]", profileRef)
	credentialKey := "api_key"
	if profile.Provider == resources.LLMProviderVertexAI {
		credentialKey = "credentials.json"
	}
	if credentialKey == "credentials.json" {
		c.addJSONSecretReference(profilePath+".credentialsSecretName", profile.CredentialsSecretName, credentialKey)
	} else {
		c.add(precreatedSecretReference, profilePath+".credentialsSecretName", profile.CredentialsSecretName, credentialKey)
	}
	if profile.OAuth2.Enabled {
		if profile.OAuth2.CredentialsSecretRef == "" {
			c.addError(fmt.Errorf("%s.oauth2.credentialsSecretRef: must be set when OAuth2 is enabled", profilePath))
		} else {
			c.add(precreatedSecretReference, profilePath+".oauth2.credentialsSecretRef",
				profile.OAuth2.CredentialsSecretRef, "client-id", "client-secret")
		}
	}
	if profile.TLSClientSecretRef != "" {
		c.add(precreatedSecretReference, profilePath+".tlsClientSecretRef", profile.TLSClientSecretRef,
			corev1.TLSCertKey, corev1.TLSPrivateKeyKey)
	}
	if profile.TLSCaSecretRef != nil {
		caKey := profile.TLSCaSecretRef.Key
		if caKey == "" {
			caKey = monitoringTLSDefaultCAKey
		}
		c.addPEMSecretReference(profilePath+".tlsCaSecretRef", profile.TLSCaSecretRef.Name, caKey)
	}
}

func appendPrecreatedFleetReferences(c *precreatedReferenceCollector, kn *kubernautv1alpha2.Kubernaut) {
	if !kn.Spec.FleetEnabled() {
		return
	}
	addCredential := func(path string, override *kubernautv1alpha2.FleetOverrideSpec) {
		name := kn.Spec.Fleet.OAuth2.CredentialsSecretRef
		if override != nil && override.OAuth2CredentialsSecretRef != "" {
			name = override.OAuth2CredentialsSecretRef
		}
		c.add(precreatedSecretReference, path, name, "client-id", "client-secret")
	}
	if kn.Spec.GatewayEnabled() {
		addCredential("spec.gateway.fleet.oauth2CredentialsSecretRef", kn.Spec.Gateway.Fleet)
	}
	addCredential("spec.remediationOrchestrator.fleet.oauth2CredentialsSecretRef", kn.Spec.RemediationOrchestrator.Fleet)
	addCredential("spec.signalProcessing.fleet.oauth2CredentialsSecretRef", kn.Spec.SignalProcessing.Fleet)
	if kn.Spec.APIFrontendEnabled() {
		addCredential("spec.apiFrontend.fleet.oauth2CredentialsSecretRef", kn.Spec.APIFrontend.Fleet)
	}
	addCredential("spec.effectivenessMonitor.fleet.oauth2CredentialsSecretRef", kn.Spec.EffectivenessMonitor.Fleet)
	addCredential("spec.kubernautAgent.fleet.oauth2CredentialsSecretRef", kn.Spec.KubernautAgent.Fleet)
	if kn.Spec.FleetMetadataCacheEnabled() {
		addCredential("spec.fleetMetadataCache.fleet.oauth2CredentialsSecretRef", kn.Spec.FleetMetadataCache.Fleet)
	}
	c.add(precreatedSecretReference, "spec.workflowExecution.fleet.oauth2CredentialsSecretRef",
		kn.Spec.WorkflowExecution.Fleet.OAuth2CredentialsSecretRef, "client-id", "client-secret")
}

func precreatedConfigurationReferences(kn *kubernautv1alpha2.Kubernaut) ([]precreatedReference, []error) {
	collector := newPrecreatedReferenceCollector()
	collector.add(precreatedConfigMapReference, "spec.aiAnalysis.policy.configMapName",
		resources.AIAnalysisPolicyName(kn), "approval.rego")
	collector.add(precreatedConfigMapReference, "spec.signalProcessing.policy.configMapName",
		resources.SignalProcessingPolicyName(kn), "policy.rego")
	appendPrecreatedOptionalReferences(collector, kn)
	return collector.references, collector.errs
}

// validateFleetTrustSecrets verifies Secret-backed Fleet CA references before
// the operator starts the migration/deployment phases. Kubernetes will reject
// a Pod that cannot mount a referenced Secret, but validating the key and PEM
// here keeps an invalid Fleet from progressing far enough to claim readiness
// and gives the CR an actionable status condition instead of a Pod event.
func (r *KubernautReconciler) validateFleetTrustSecrets(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	if !kn.Spec.FleetEnabled() {
		return nil
	}

	lanes := []struct {
		path  string
		trust *kubernautv1alpha2.FleetTrustSpec
	}{
		{path: "spec.fleet.mcpGateway.tls", trust: kn.Spec.Fleet.MCPGateway.TLS},
		{path: "spec.fleet.oauth2.tls", trust: kn.Spec.Fleet.OAuth2.TLS},
		{path: "spec.fleetMetadataCache.sources.acm.tls", trust: func() *kubernautv1alpha2.FleetTrustSpec {
			if kn.Spec.FleetMetadataCache.Sources == nil || kn.Spec.FleetMetadataCache.Sources.ACM == nil {
				return nil
			}
			return kn.Spec.FleetMetadataCache.Sources.ACM.TLS
		}()},
	}
	for _, lane := range lanes {
		if lane.trust == nil || lane.trust.Source != kubernautv1alpha2.FleetTrustSourceSecret || lane.trust.CACertSecretRef == nil {
			continue
		}

		secretName := lane.trust.CACertSecretRef.Name
		secretKey := lane.trust.CACertSecretRef.Key
		if secretKey == "" {
			secretKey = "ca.crt"
		}
		secret := &corev1.Secret{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: secretName}, secret); err != nil {
			return fmt.Errorf("%s.caCertSecretRef: secret %q could not be read: %w", lane.path, secretName, err)
		}
		caPEM, ok := secret.Data[secretKey]
		if !ok || len(caPEM) == 0 {
			return fmt.Errorf("%s.caCertSecretRef: secret %q is missing key %q", lane.path, secretName, secretKey)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return fmt.Errorf("%s.caCertSecretRef: secret %q key %q does not contain valid ca pem", lane.path, secretName, secretKey)
		}
	}
	return nil
}

// fleetTrustSecretToKubernaut maps changes to administrator-owned Fleet CA
// Secrets back to the singleton CR. The operator remains read-only with
// respect to these Secrets; the event only causes revalidation and, for a
// valid revision, a dependent workload rollout.
func (r *KubernautReconciler) fleetTrustSecretToKubernaut(ctx context.Context, object client.Object) []reconcile.Request {
	secret, ok := object.(*corev1.Secret)
	if !ok || secret == nil {
		return nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	instances := &kubernautv1alpha2.KubernautList{}
	if err := reader.List(ctx, instances); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list Kubernaut resources for Fleet trust Secret event",
			"namespace", secret.Namespace, "name", secret.Name)
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Name: kubernautv1alpha2.SingletonName, Namespace: secret.Namespace,
		}}}
	}
	requests := make([]reconcile.Request, 0, len(instances.Items))
	for index := range instances.Items {
		kn := &instances.Items[index]
		if kn.Namespace == secret.Namespace && fleetTrustSecretReferenced(kn, secret.Name) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(kn)})
		}
	}
	return requests
}

// fleetTrustSecretReferenced reports whether an active Fleet trust lane uses
// the named Secret in the Kubernaut resource namespace.
func fleetTrustSecretReferenced(kn *kubernautv1alpha2.Kubernaut, name string) bool {
	if !kn.Spec.FleetEnabled() {
		return false
	}
	refs := make([]*kubernautv1alpha2.FleetTrustSpec, 0, 4)
	// #647: the FMC ACM source CA lane exists only when FMC is the active
	// backend (validated upstream of any watch event), so no extra enable
	// guard is needed here. A watch event's value is a prompt PhaseError on
	// Secret deletion and re-heal on re-creation; content rotation is
	// handled by FMC's CA reloader, so an update event changes no rendered
	// spec by design.
	if kn.Spec.FleetMetadataCache.Sources != nil && kn.Spec.FleetMetadataCache.Sources.ACM != nil {
		refs = append(refs, kn.Spec.FleetMetadataCache.Sources.ACM.TLS)
	}
	refs = append(refs, kn.Spec.Fleet.MCPGateway.TLS, kn.Spec.Fleet.OAuth2.TLS)
	for _, trust := range refs {
		if trust != nil && trust.Source == kubernautv1alpha2.FleetTrustSourceSecret && trust.CACertSecretRef != nil && trust.CACertSecretRef.Name == name {
			return true
		}
	}
	return false
}

// fleetMCPGatewayTrustRevision returns a non-sensitive rollout revision for
// the MCP Gateway CA Secret. Kubernetes refreshes Secret volumes in place, but
// the MCP client loads its CA when a session is constructed; a Deployment
// rollout is therefore the explicit freshness boundary. External file sources
// remain administrator-managed and are not observable here.
func (r *KubernautReconciler) fleetMCPGatewayTrustRevision(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) (string, error) {
	if !kn.Spec.FleetEnabled() {
		return "", nil
	}
	trust := kn.Spec.Fleet.MCPGateway.TLS
	if trust == nil || trust.Source != kubernautv1alpha2.FleetTrustSourceSecret || trust.CACertSecretRef == nil {
		return "", nil
	}
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: kn.Namespace, Name: trust.CACertSecretRef.Name}
	if err := r.Get(ctx, key, secret); err != nil {
		return "", fmt.Errorf("reading MCP Gateway CA Secret %q for rollout revision: %w", key.Name, err)
	}
	return resources.ConfigMapDataHash(map[string]string{
		"namespace":       secret.Namespace,
		"name":            secret.Name,
		"resourceVersion": secret.ResourceVersion,
	}), nil
}

// fleetTokenSecretDefaultKey is the default key for Fleet bearer-token
// Secret references (matches kubebuilder:default="token" on SecretKeyRef).
const fleetTokenSecretDefaultKey = "token"

// validateFleetMetadataCacheACMSourceSecrets verifies the FMC ACM source's
// bearer-token Secret before the deployment phases (#647). Fail-closed at
// validation time instead of a Pod stuck in ContainerCreating (FedRAMP
// CM-7, OWASP ASVS v5.0.0-V5.1.1); the CA Secret is covered by
// validateFleetTrustSecrets' sources.acm lane. Healing relies on the same
// requeue-retry behavior as the scope-check token lane: creating the Secret
// triggers revalidation on the next reconcile.
func (r *KubernautReconciler) validateFleetMetadataCacheACMSourceSecrets(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	sources := kn.Spec.FleetMetadataCache.Sources
	if !kn.Spec.FleetMetadataCacheEnabled() || sources == nil || sources.ACM == nil || sources.ACM.TokenSecretRef == nil {
		return nil
	}
	ref := sources.ACM.TokenSecretRef
	key := ref.Key
	if key == "" {
		key = fleetTokenSecretDefaultKey
	}
	if err := r.validateSecret(ctx, kn.Namespace, ref.Name, []string{key}); err != nil {
		return fmt.Errorf("spec.fleetMetadataCache.sources.acm.tokenSecretRef: %w", err)
	}
	return nil
}

// validateMonitoringTLS verifies optional administrator-provided monitoring
// Secret material before dependent workloads are deployed. An omitted
// reference deliberately uses the process trust store.
func (r *KubernautReconciler) validateMonitoringTLS(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	tls := kn.Spec.Monitoring.TLS
	if tls == nil || tls.CACertSecretRef == nil {
		return nil
	}
	if tls.CACertSecretRef.Name == "" {
		return fmt.Errorf("spec.monitoring.tls.caCertSecretRef is required when configured")
	}
	return r.validateMonitoringTLSSecret(ctx, kn.Namespace, tls.CACertSecretRef)
}

// validateMonitoringTLSSecret verifies the referenced Secret exists and
// contains only currently valid CA certificates at the selected key.
func (r *KubernautReconciler) validateMonitoringTLSSecret(ctx context.Context, namespace string, ref *kubernautv1alpha2.CACertSecretRef) error {
	key := ref.Key
	if key == "" {
		key = monitoringTLSDefaultCAKey
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, secret); err != nil {
		return fmt.Errorf("monitoring tls secret %q could not be read: %w", ref.Name, err)
	}
	data, ok := secret.Data[key]
	if !ok || len(data) == 0 {
		return fmt.Errorf("monitoring tls secret %q is missing key %q", ref.Name, key)
	}
	return validateMonitoringTLSCAData(data, ref.Name, key)
}

// validateMonitoringTLSCAData rejects malformed, non-CA, expired, or
// not-yet-valid certificates from monitoring trust material.
func validateMonitoringTLSCAData(data []byte, name, key string) error {
	certificates, err := parseTelemetryCertificates(data)
	if err != nil {
		return fmt.Errorf("monitoring tls secret %q key %q does not contain valid ca pem: %w", name, key, err)
	}
	now := time.Now()
	for _, certificate := range certificates {
		if !certificate.IsCA {
			return fmt.Errorf("monitoring tls secret %q key %q contains a non-ca certificate", name, key)
		}
		if now.Before(certificate.NotBefore) || now.After(certificate.NotAfter) {
			return fmt.Errorf("monitoring tls secret %q key %q contains an expired or not-yet-valid ca certificate", name, key)
		}
	}
	return nil
}

// validateAnsibleConfig evaluates the AnsibleReady condition based on the
// current CR spec and cluster state. It returns a condition to be set in the
// status patch. When ansible is disabled, it returns True/Disabled. When
// enabled, it validates the token Secret exists and contains the expected key.
// This method is non-blocking: it never returns an error or sets PhaseError.
func (r *KubernautReconciler) validateAnsibleConfig(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) metav1.Condition {
	ansible := kn.Spec.WorkflowExecution.Ansible
	if !ansible.Enabled {
		return metav1.Condition{
			Type:               kubernautv1alpha2.ConditionAnsibleReady,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonAnsibleDisabled,
			Message:            "Ansible integration is disabled",
			ObservedGeneration: kn.Generation,
		}
	}

	if ansible.TokenSecretRef == nil {
		return metav1.Condition{
			Type:               kubernautv1alpha2.ConditionAnsibleReady,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonAnsibleTokenNotFound,
			Message:            "spec.workflowExecution.ansible.tokenSecretRef is not configured",
			ObservedGeneration: kn.Generation,
		}
	}

	secret := &corev1.Secret{}
	secretKey := client.ObjectKey{
		Namespace: kn.Namespace,
		Name:      ansible.TokenSecretRef.Name,
	}
	if err := r.Get(ctx, secretKey, secret); err != nil {
		return metav1.Condition{
			Type:               kubernautv1alpha2.ConditionAnsibleReady,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonAnsibleTokenNotFound,
			Message:            fmt.Sprintf("Secret %q not found", secretKey.Name),
			ObservedGeneration: kn.Generation,
		}
	}

	tokenKey := ansible.TokenSecretRef.Key
	if tokenKey == "" {
		tokenKey = "token"
	}
	if _, ok := secret.Data[tokenKey]; !ok {
		return metav1.Condition{
			Type:               kubernautv1alpha2.ConditionAnsibleReady,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonAnsibleTokenKeyMissing,
			Message:            fmt.Sprintf("Secret %q is missing key %q", secretKey.Name, tokenKey),
			ObservedGeneration: kn.Generation,
		}
	}

	return metav1.Condition{
		Type:               kubernautv1alpha2.ConditionAnsibleReady,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonAnsibleReady,
		Message:            "Ansible token Secret is valid",
		ObservedGeneration: kn.Generation,
	}
}

// validateAlertManagerAuthConfig evaluates the AlertManagerAuthConfigured
// condition (#377) based on spec.gateway.auth and
// cluster state. It mirrors validateAnsibleConfig's BYO-token-Secret
// validation shape. When Gateway is disabled or authentication is disabled
// (including the default), the condition is intentionally True with an
// observable reason.
// When authentication is enabled but the nested field is unset,
// resources.GatewayAlertManagerConfig still renders a valid unauthenticated
// AlertmanagerConfig, so this reports False without blocking reconciliation --
// non-blocking by design, matching validateAnsibleConfig's contract (never
// returns an error or sets PhaseError).
func (r *KubernautReconciler) validateAlertManagerAuthConfig(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) metav1.Condition {
	if !kn.Spec.GatewayEnabled() {
		return metav1.Condition{
			Type:               kubernautv1alpha2.ConditionAlertManagerAuthConfigured,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonAlertManagerAuthGatewayDisabled,
			Message:            "Gateway is disabled",
			ObservedGeneration: kn.Generation,
		}
	}

	if !kn.Spec.Gateway.Auth.AuthenticationEnabled() {
		return metav1.Condition{
			Type:               kubernautv1alpha2.ConditionAlertManagerAuthConfigured,
			Status:             metav1.ConditionTrue,
			Reason:             ReasonAlertManagerAuthDisabled,
			Message:            "Gateway authentication is disabled; set spec.gateway.auth.enabled=true to enable it",
			ObservedGeneration: kn.Generation,
		}
	}

	secretName := kn.Spec.Gateway.Auth.AlertManager.TokenSecretName
	if secretName == "" {
		return metav1.Condition{
			Type:   kubernautv1alpha2.ConditionAlertManagerAuthConfigured,
			Status: metav1.ConditionFalse,
			Reason: ReasonAlertManagerAuthNotConfigured,
			Message: "spec.gateway.auth.alertManager.tokenSecretName is not set -- AlertManager's webhook calls to " +
				"Gateway will be unauthenticated and rejected; see docs/installation/03-deploy.md",
			ObservedGeneration: kn.Generation,
		}
	}

	secret := &corev1.Secret{}
	secretKey := client.ObjectKey{Namespace: kn.Namespace, Name: secretName}
	if err := r.Get(ctx, secretKey, secret); err != nil {
		return metav1.Condition{
			Type:               kubernautv1alpha2.ConditionAlertManagerAuthConfigured,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonAlertManagerAuthSecretMissing,
			Message:            fmt.Sprintf("Secret %q not found", secretName),
			ObservedGeneration: kn.Generation,
		}
	}

	if _, ok := secret.Data["token"]; !ok {
		return metav1.Condition{
			Type:               kubernautv1alpha2.ConditionAlertManagerAuthConfigured,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonAlertManagerAuthKeyMissing,
			Message:            fmt.Sprintf("Secret %q is missing key %q", secretName, "token"),
			ObservedGeneration: kn.Generation,
		}
	}

	return metav1.Condition{
		Type:               kubernautv1alpha2.ConditionAlertManagerAuthConfigured,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonAlertManagerAuthReady,
		Message:            fmt.Sprintf("AlertManager gateway token Secret %q is valid", secretName),
		ObservedGeneration: kn.Generation,
	}
}

func (r *KubernautReconciler) setConditionAndRequeue(
	ctx context.Context, kn *kubernautv1alpha2.Kubernaut,
	condType string, reason, message string,
) (ctrl.Result, error) {
	if err := r.patchStatus(ctx, kn, func() {
		meta.SetStatusCondition(&kn.Status.Conditions, metav1.Condition{
			Type: condType, Status: metav1.ConditionFalse, Reason: reason, Message: message,
			ObservedGeneration: kn.Generation,
		})
		r.setPhase(kn, kubernautv1alpha2.PhaseError)
	}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueError}, nil
}

// resolveClusterTLSProfile reads the OpenShift APIServer CR and maps the
// cluster-wide TLS security profile to a service-consumable profile name.
// Returns "" on non-OCP clusters or when the profile is unset.
func (r *KubernautReconciler) resolveClusterTLSProfile(ctx context.Context) string {
	log := logf.FromContext(ctx)
	apiServer := &configv1.APIServer{}
	if err := r.Get(ctx, client.ObjectKey{Name: "cluster"}, apiServer); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			log.V(1).Info("APIServer CR not found (non-OCP cluster), skipping TLS profile injection")
			return ""
		}
		log.V(1).Info("failed to read APIServer CR, skipping TLS profile injection", "error", err)
		return ""
	}
	profile := resources.MapTLSProfile(apiServer.Spec.TLSSecurityProfile)
	if profile != "" {
		log.V(1).Info("resolved cluster TLS profile", "profile", profile)
	}
	return profile
}

// openShiftPlatformDetected reports whether discovery exposes an OpenShift
// platform API. The empty TLS mode is valid only for that optional adapter;
// generic Kubernetes clusters must choose an explicit source instead of
// silently inheriting service-CA annotations. A typed NotFound is not treated
// as capability evidence: a real OpenShift cluster publishes the cluster
// Ingress configuration object, while fake clients and generic API servers can
// otherwise return the same error for an unregistered optional type.
func (r *KubernautReconciler) openShiftPlatformDetected(ctx context.Context) bool {
	mapper := r.RESTMapper()
	if openShiftAPIServerWatchSupported(mapper) {
		return true
	}
	if mapper != nil {
		if _, err := mapper.RESTMapping(schema.GroupKind{Group: configv1.GroupName, Kind: "Ingress"}); err == nil {
			return true
		}
	}
	// A fake or minimal client may not expose a populated RESTMapper even when
	// the optional API is registered. A successful typed read is sufficient
	// positive evidence; NotFound is deliberately fail-closed.
	ingress := &configv1.Ingress{}
	err := r.Get(ctx, client.ObjectKey{Name: "cluster"}, ingress)
	return err == nil
}

// validateTLSConfiguration checks the selected source before any workload is
// deployed. OpenShift service-CA material is created asynchronously after
// Services exist, so the optional adapter is validated by capability and is
// allowed to complete its normal injection cycle. Explicit sources must be
// usable before the operator claims TLS readiness.
func (r *KubernautReconciler) validateTLSConfiguration(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
) (resources.TLSMaterial, error) {
	material, err := resources.ResolveTLSMaterial(kn)
	if err != nil {
		return resources.TLSMaterial{}, err
	}
	switch material.Source {
	case resources.TLSMaterialSourceServiceCA:
		if !r.openShiftPlatformDetected(ctx) {
			return resources.TLSMaterial{}, fmt.Errorf("tls.mode is unset or service-ca and OpenShift service-CA capability was not discovered; select manual or cert-manager")
		}
	default:
		if err := r.validateExplicitTLS(ctx, kn, material); err != nil {
			return resources.TLSMaterial{}, err
		}
	}
	return material, nil
}

func (r *KubernautReconciler) validateExplicitTLS(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
) error {
	if material.Source == resources.TLSMaterialSourceCertManager {
		if err := r.validateCertManagerTLS(ctx, kn); err != nil {
			return err
		}
	}
	ca, err := r.readRuntimeTLSCA(ctx, kn, material)
	if err != nil {
		return err
	}
	if err := resources.ValidateInternalCASecretForSource(ca, material.Source); err != nil {
		return err
	}
	if err := r.validateRuntimeTLSSecrets(ctx, kn, material, ca); err != nil {
		return err
	}
	if err := r.validateDataStorageSigningCertificate(ctx, kn); err != nil {
		return err
	}
	return r.validateTLSWebhookReadiness(ctx, kn, material)
}

func (r *KubernautReconciler) validateCertManagerTLS(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	if resources.CertManagerTLSProvisioningEnabled(kn) {
		if err := r.ensureCertManagerTLSResources(ctx, kn); err != nil {
			return err
		}
		return r.validateCertManagerCertificatesReady(ctx, kn)
	}
	return r.validateCertManagerIssuer(ctx, kn)
}

func (r *KubernautReconciler) validateRuntimeTLSSecrets(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
	ca *corev1.Secret,
) error {
	for serviceKey, secretName := range material.ServiceTLSSecretNames {
		if err := r.validateRuntimeTLSSecret(ctx, kn, material, ca, serviceKey, secretName); err != nil {
			return err
		}
	}
	return nil
}

func (r *KubernautReconciler) validateRuntimeTLSSecret(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
	ca *corev1.Secret,
	serviceKey, secretName string,
) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: secretName}, secret); err != nil {
		return fmt.Errorf("reading runtime TLS secret %q for %s: %w", secretName, serviceKey, err)
	}
	if serviceKey == resources.TLSServiceAuthWebhook &&
		((material.Source == resources.TLSMaterialSourceCertManager && resources.CertManagerTLSProvisioningEnabled(kn)) ||
			kn.Spec.TLS.Mode == kubernautv1alpha2.TLSModeManual) {
		if err := resources.ValidateAuthWebhookTLSSecret(secret, kn.Namespace); err != nil {
			return fmt.Errorf("validating AuthWebhook TLS secret %q: %w", secretName, err)
		}
		return nil
	}
	if err := resources.ValidateServingTLSSecretForServiceWithSource(secret, ca, serviceKey, kn.Namespace, material.Source); err != nil {
		return fmt.Errorf("validating runtime TLS secret %q for %s: %w", secretName, serviceKey, err)
	}
	return nil
}

func (r *KubernautReconciler) validateTLSWebhookReadiness(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
) error {
	if material.Source == resources.TLSMaterialSourceCertManager && resources.CertManagerTLSProvisioningEnabled(kn) {
		if err := r.ensureCertManagerWebhookConfigurations(ctx, kn); err != nil {
			return err
		}
		if err := r.bootstrapWebhookCABundles(ctx, kn, material); err != nil {
			return err
		}
		return r.validateWebhookCABundles(ctx, kn)
	}
	if kn.Spec.TLS.Mode == kubernautv1alpha2.TLSModeManual {
		if err := r.ensureManualWebhookConfigurations(ctx, kn); err != nil {
			return err
		}
		if err := r.bootstrapWebhookCABundles(ctx, kn, material); err != nil {
			return err
		}
		return r.validateWebhookCABundles(ctx, kn)
	}
	return nil
}

// bootstrapWebhookCABundles converges the kubernaut#2759 stuck state: when no
// external writer (cert-manager cainjector or an administrator) has populated
// the AuthWebhook webhook clientConfig.caBundle, the operator fills the empty
// entries from the AuthWebhook Secret's own ca.crt so the phase machine can
// progress instead of deadlocking on TLSReady=False. Filled entries are
// recorded by webhook name in the managed-set annotation and rotated when the
// Secret's ca.crt changes — in the converged state the operator is the only
// writer, so it must also be the rotation owner. Rotation keeps the previous
// CA generation trusted (dual-CA overlap) so pods still serving the old
// certificate stay verifiable while they restart. Entries outside the managed
// set are never touched, so cainjector or an administrator keeps rotation
// authority over them. The bundle is published only after the serving
// certificate is verified to chain to it, and every write goes through the
// resource ownership gate like the ensure path. A NotFound configuration is
// tolerated because the ensure step ran first; the subsequent validate re-read
// surfaces a genuine deletion. When both configurations are already fully
// populated but unattributed, the fast path delegates to
// stampMatchingAuthWebhookCABundles so retained state whose entries already
// equal the verified bundle still receives the ownership annotations.
func (r *KubernautReconciler) bootstrapWebhookCABundles(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
) error {
	mutating, validating, err := r.authWebhookWebhookConfigurations(ctx, kn)
	if err != nil || mutating == nil || validating == nil {
		return err
	}
	mutatingManaged := mutating.Annotations[resources.AnnotationAuthWebhookCABundleEntries]
	validatingManaged := validating.Annotations[resources.AnnotationAuthWebhookCABundleEntries]
	if webhookCABundleReadyMutating(mutating.Webhooks) == nil && webhookCABundleReadyValidating(validating.Webhooks) == nil &&
		mutatingManaged == "" && validatingManaged == "" {
		return r.stampRetainedAuthWebhookCABundles(ctx, kn, material, mutating, validating)
	}
	// Defense in depth: the ensure path already ran the ownership gate, but the
	// bootstrap writes trust material, so it re-authorizes on its own.
	for _, object := range []client.Object{mutating, validating} {
		if err := r.checkResourceOwnership(ctx, kn, object, false); err != nil {
			return err
		}
	}
	bundle, secretName, err := r.authWebhookBootstrapBundle(ctx, kn, material)
	if err != nil {
		return err
	}
	revision := resources.CABundleRevision(bundle)
	// Each configuration records its own convergence so a partial write
	// failure still leaves the successful half observable.
	changed, managed := refreshMutatingWebhookCABundles(mutating.Webhooks, bundle, mutatingManaged)
	if changed > 0 {
		stampAuthWebhookCABundleOwnership(mutating, revision, managed)
		if err := r.Update(ctx, mutating); err != nil {
			return fmt.Errorf("bootstrapping AuthWebhook MutatingWebhookConfiguration CA bundle: %w", err)
		}
		r.recordWebhookCABundleBootstrap(ctx, kn, secretName, changed)
	}
	validatingChanged, validatingManaged := refreshValidatingWebhookCABundles(validating.Webhooks, bundle, validatingManaged)
	if validatingChanged > 0 {
		stampAuthWebhookCABundleOwnership(validating, revision, validatingManaged)
		if err := r.Update(ctx, validating); err != nil {
			return fmt.Errorf("bootstrapping AuthWebhook ValidatingWebhookConfiguration CA bundle: %w", err)
		}
		r.recordWebhookCABundleBootstrap(ctx, kn, secretName, validatingChanged)
	}
	// The refresh pass never stamps a configuration whose entries a foreign
	// writer already filled: with nothing to fill or rotate it reports zero
	// changes. The per-configuration attribution pass closes that gap, and
	// also converges the half left unattributed when a prior stamp write
	// failed mid-pair.
	return r.stampMatchingAuthWebhookCABundles(ctx, kn, mutating, validating, bundle)
}

// stampRetainedAuthWebhookCABundles handles the kubernaut#722 retained
// state: both configurations fully populated by a foreign writer and
// unattributed. Attribution is best effort here — an unavailable verified
// bundle leaves the state as it was, because the readiness validation fails
// closed on unusable secrets elsewhere in the reconcile.
func (r *KubernautReconciler) stampRetainedAuthWebhookCABundles(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
	mutating *admissionregistrationv1.MutatingWebhookConfiguration,
	validating *admissionregistrationv1.ValidatingWebhookConfiguration,
) error {
	bundle, _, err := r.authWebhookBootstrapBundle(ctx, kn, material)
	if err != nil {
		logf.FromContext(ctx).Info("skipping AuthWebhook caBundle ownership stamp: no verified bundle",
			"error", err.Error(), "generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
		return nil
	}
	return r.stampMatchingAuthWebhookCABundles(ctx, kn, mutating, validating, bundle)
}

// stampMatchingAuthWebhookCABundles attributes each ready-but-unattributed
// AuthWebhook configuration to the operator when every entry byte-equals the
// verified Secret ca.crt (kubernaut-operator#722): it stamps the ownership
// annotations without rewriting the bundle bytes. Eligibility is evaluated
// per configuration so a partial write failure still converges the other on
// retry. Entries that differ from, or merely contain, the verified bundle
// stay unattributed per the never-claim-foreign contract (kubernaut#701).
func (r *KubernautReconciler) stampMatchingAuthWebhookCABundles(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	mutating *admissionregistrationv1.MutatingWebhookConfiguration,
	validating *admissionregistrationv1.ValidatingWebhookConfiguration,
	bundle []byte,
) error {
	// Defense in depth: the stamp writes attribution the harness gate trusts,
	// so it re-authorizes like the bootstrap's own writes do, before writing
	// anything. On the refresh path this re-checks what the gate at the top
	// of the pass already verified: with no concurrent writer the outcome is
	// the same and nothing is patched; a conflict introduced mid-reconcile
	// patches status exactly as the first gate would. This method is also
	// the retained-state fast path's only gate.
	for _, object := range []client.Object{mutating, validating} {
		if err := r.checkResourceOwnership(ctx, kn, object, false); err != nil {
			return err
		}
	}
	revision := resources.CABundleRevision(bundle)
	if matched, names := authWebhookCABundlesMatchMutating(mutating.Webhooks, bundle); matched &&
		mutating.Annotations[resources.AnnotationAuthWebhookCABundleEntries] == "" {
		stampAuthWebhookCABundleOwnership(mutating, revision, names)
		if err := r.Update(ctx, mutating); err != nil {
			return fmt.Errorf("stamping AuthWebhook MutatingWebhookConfiguration CA bundle ownership: %w", err)
		}
		logf.FromContext(ctx).Info("stamped AuthWebhook MutatingWebhookConfiguration CA bundle ownership",
			"name", mutating.Name, "revision", revision,
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
	}
	if matched, names := authWebhookCABundlesMatchValidating(validating.Webhooks, bundle); matched &&
		validating.Annotations[resources.AnnotationAuthWebhookCABundleEntries] == "" {
		stampAuthWebhookCABundleOwnership(validating, revision, names)
		if err := r.Update(ctx, validating); err != nil {
			return fmt.Errorf("stamping AuthWebhook ValidatingWebhookConfiguration CA bundle ownership: %w", err)
		}
		logf.FromContext(ctx).Info("stamped AuthWebhook ValidatingWebhookConfiguration CA bundle ownership",
			"name", validating.Name, "revision", revision,
			"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
	}
	return nil
}

// authWebhookCABundlesMatchMutating reports whether every entry's caBundle
// byte-equals the verified bundle, and the comma-joined entry names that would
// be claimed as managed.
func authWebhookCABundlesMatchMutating(webhooks []admissionregistrationv1.MutatingWebhook, bundle []byte) (bool, string) {
	if len(webhooks) == 0 {
		return false, ""
	}
	names := make([]string, 0, len(webhooks))
	for index := range webhooks {
		if !bytes.Equal(webhooks[index].ClientConfig.CABundle, bundle) {
			return false, ""
		}
		names = append(names, webhooks[index].Name)
	}
	return true, strings.Join(names, ",")
}

func authWebhookCABundlesMatchValidating(webhooks []admissionregistrationv1.ValidatingWebhook, bundle []byte) (bool, string) {
	if len(webhooks) == 0 {
		return false, ""
	}
	names := make([]string, 0, len(webhooks))
	for index := range webhooks {
		if !bytes.Equal(webhooks[index].ClientConfig.CABundle, bundle) {
			return false, ""
		}
		names = append(names, webhooks[index].Name)
	}
	return true, strings.Join(names, ",")
}

// authWebhookWebhookConfigurations reads both live AuthWebhook webhook
// configurations for the bootstrap. A NotFound configuration returns nil
// objects without error: the ensure step ran first, so a miss is a race the
// next reconcile (or the subsequent validate re-read) surfaces.
func (r *KubernautReconciler) authWebhookWebhookConfigurations(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
) (*admissionregistrationv1.MutatingWebhookConfiguration, *admissionregistrationv1.ValidatingWebhookConfiguration, error) {
	mutating := &admissionregistrationv1.MutatingWebhookConfiguration{}
	if err := r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mutating); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("reading AuthWebhook MutatingWebhookConfiguration for CA bootstrap: %w", err)
	}
	validating := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, validating); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("reading AuthWebhook ValidatingWebhookConfiguration for CA bootstrap: %w", err)
	}
	return mutating, validating, nil
}

// authWebhookBootstrapBundle resolves the trusted CA bundle for the bootstrap
// from the AuthWebhook Secret's own ca.crt. It fails closed: a missing or
// untrusted bundle is an error, never a silent pass or a fallback to the
// inter-service CA, which is a separate trust domain.
func (r *KubernautReconciler) authWebhookBootstrapBundle(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
) ([]byte, string, error) {
	secretName := material.ServiceTLSSecretNames[resources.TLSServiceAuthWebhook]
	if secretName == "" {
		return nil, secretName, fmt.Errorf("authwebhook TLS secret name is not configured for CA bootstrap")
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: secretName}, secret); err != nil {
		return nil, secretName, fmt.Errorf("reading AuthWebhook TLS secret %q for CA bootstrap: %w", secretName, err)
	}
	bundle, err := resources.AuthWebhookTrustedCABundle(secret)
	if err != nil {
		return nil, secretName, fmt.Errorf("bootstrapping AuthWebhook CA bundle from secret %q: %w", secretName, err)
	}
	return bundle, secretName, nil
}

// recordWebhookCABundleBootstrap logs and events one configuration's
// successful convergence. Callers only invoke it with a positive entry count.
func (r *KubernautReconciler) recordWebhookCABundleBootstrap(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	secretName string,
	bootstrapped int,
) {
	logf.FromContext(ctx).Info("converged AuthWebhook webhook caBundle entries from secret",
		"secret", secretName, "entries", bootstrapped,
		"generation", kn.Generation, "resourceVersion", kn.ResourceVersion)
	if r.Recorder != nil {
		r.Recorder.Eventf(kn, nil, corev1.EventTypeNormal, ReasonTLSWebhookCABundleBootstrapped, "Reconcile",
			"bootstrapped or rotated %d AuthWebhook clientConfig.caBundle entries from secret %s", bootstrapped, secretName)
	}
}

// refreshMutatingWebhookCABundles fills empty clientConfig.caBundle entries
// with the trusted bundle and rotates entries whose webhook names are recorded
// in the operator's managed set when the bundle changed. The rotation value
// keeps the previous CA generation trusted (AuthWebhookCABundleOverlap) so
// pods still serving the old certificate stay verifiable while they restart.
// Entries outside the managed set keep their writer (cert-manager cainjector
// or an administrator) as rotation owner. It returns how many entries changed
// and the managed webhook names after the pass.
func refreshMutatingWebhookCABundles(webhooks []admissionregistrationv1.MutatingWebhook, bundle []byte, managedNames string) (int, string) {
	changed := 0
	managed := make([]string, 0, len(webhooks))
	for index := range webhooks {
		current := webhooks[index].ClientConfig.CABundle
		if len(current) == 0 {
			webhooks[index].ClientConfig.CABundle = append([]byte(nil), bundle...)
			changed++
			managed = append(managed, webhooks[index].Name)
			continue
		}
		entryManaged := isManagedAuthWebhookCABundleEntry(webhooks[index].Name, managedNames)
		if entryManaged && bytes.Contains(current, bundle) {
			// Already current: retain ownership so later rotations keep
			// updating this entry.
			managed = append(managed, webhooks[index].Name)
			continue
		}
		if !entryManaged {
			continue
		}
		webhooks[index].ClientConfig.CABundle = resources.AuthWebhookCABundleOverlap(current, bundle)
		changed++
		managed = append(managed, webhooks[index].Name)
	}
	return changed, strings.Join(managed, ",")
}

// refreshValidatingWebhookCABundles is the ValidatingWebhookConfiguration twin
// of refreshMutatingWebhookCABundles.
func refreshValidatingWebhookCABundles(webhooks []admissionregistrationv1.ValidatingWebhook, bundle []byte, managedNames string) (int, string) {
	changed := 0
	managed := make([]string, 0, len(webhooks))
	for index := range webhooks {
		current := webhooks[index].ClientConfig.CABundle
		if len(current) == 0 {
			webhooks[index].ClientConfig.CABundle = append([]byte(nil), bundle...)
			changed++
			managed = append(managed, webhooks[index].Name)
			continue
		}
		entryManaged := isManagedAuthWebhookCABundleEntry(webhooks[index].Name, managedNames)
		if entryManaged && bytes.Contains(current, bundle) {
			// Already current: retain ownership so later rotations keep
			// updating this entry.
			managed = append(managed, webhooks[index].Name)
			continue
		}
		if !entryManaged {
			continue
		}
		webhooks[index].ClientConfig.CABundle = resources.AuthWebhookCABundleOverlap(current, bundle)
		changed++
		managed = append(managed, webhooks[index].Name)
	}
	return changed, strings.Join(managed, ",")
}

// isManagedAuthWebhookCABundleEntry reports whether a webhook name is recorded
// in the operator's managed set for the configuration.
func isManagedAuthWebhookCABundleEntry(name, managedNames string) bool {
	for _, managed := range strings.Split(managedNames, ",") {
		if managed == name {
			return true
		}
	}
	return false
}

// stampAuthWebhookCABundleOwnership records the published bundle generation
// digest and the webhook names whose entries the operator now manages, so a
// later reconcile can rotate its own entries and never claim foreign ones.
func stampAuthWebhookCABundleOwnership(config client.Object, revision, managedNames string) {
	annotations := config.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[resources.AnnotationAuthWebhookCABundleRevision] = revision
	annotations[resources.AnnotationAuthWebhookCABundleEntries] = managedNames
	config.SetAnnotations(annotations)
}

// ensureRuntimeTLS resolves the selected source for deployment wiring. The
// operator never creates runtime TLS Secrets; manual material remains external
// input and cert-manager remains the output owner.
func (r *KubernautReconciler) ensureRuntimeTLS(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
) (resources.TLSMaterial, []byte, error) {
	material, err := resources.ResolveTLSMaterial(kn)
	if err != nil {
		return resources.TLSMaterial{}, nil, err
	}
	if material.Source == resources.TLSMaterialSourceServiceCA {
		return material, nil, nil
	}

	if material.Source == resources.TLSMaterialSourceCertManager && resources.CertManagerTLSProvisioningEnabled(kn) {
		if err := r.ensureCertManagerTLSResources(ctx, kn); err != nil {
			return resources.TLSMaterial{}, nil, err
		}
	}

	ca, err := r.readRuntimeTLSCA(ctx, kn, material)
	if err != nil {
		return resources.TLSMaterial{}, nil, err
	}
	caPEM, err := resources.InternalCAPEMForSource(ca, material.Source)
	if err != nil {
		return resources.TLSMaterial{}, nil, err
	}
	if err := r.validateDataStorageSigningCertificate(ctx, kn); err != nil {
		return resources.TLSMaterial{}, nil, err
	}
	return material, caPEM, nil
}

func (r *KubernautReconciler) validateDataStorageSigningCertificate(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	secretName := resources.DataStorageSigningSecretName(kn)
	if secretName == "" {
		return nil
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: secretName}, secret); err != nil {
		return fmt.Errorf("reading DataStorage signing certificate Secret %q: %w", secretName, err)
	}
	if err := resources.ValidateDataStorageSigningTLSSecret(secret); err != nil {
		return fmt.Errorf("validating DataStorage signing certificate Secret %q: %w", secretName, err)
	}
	return nil
}

func (r *KubernautReconciler) validateCertManagerCertificatesReady(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	certificates, err := resources.CertManagerTLSResources(kn)
	if err != nil {
		return fmt.Errorf("building cert-manager readiness set: %w", err)
	}
	for _, desired := range certificates {
		if desired.GetKind() != "Certificate" {
			continue
		}
		certificate := &unstructured.Unstructured{}
		certificate.SetAPIVersion(desired.GetAPIVersion())
		certificate.SetKind(desired.GetKind())
		key := client.ObjectKey{Name: desired.GetName(), Namespace: desired.GetNamespace()}
		if err := r.Get(ctx, key, certificate); err != nil {
			return fmt.Errorf("reading cert-manager Certificate %q: %w", key, err)
		}

		conditions, found, err := unstructured.NestedSlice(certificate.Object, "status", "conditions")
		if err != nil {
			return fmt.Errorf("reading cert-manager Certificate %q conditions: %w", key, err)
		}
		if !found {
			return fmt.Errorf("cert-manager Certificate %q is not ready: Ready condition is absent", key)
		}
		ready, reason, message := certManagerReadyCondition(conditions)
		if !ready {
			status := "unknown"
			if reason != "" {
				status = reason
			}
			if message != "" {
				status += ": " + message
			}
			return fmt.Errorf("cert-manager Certificate %q is not ready (%s)", key, status)
		}
	}
	return nil
}

func certManagerReadyCondition(conditions []interface{}) (bool, string, string) {
	for _, rawCondition := range conditions {
		condition, ok := rawCondition.(map[string]interface{})
		if !ok {
			continue
		}
		conditionType, _, _ := unstructured.NestedString(condition, "type")
		if conditionType != "Ready" {
			continue
		}
		status, _, _ := unstructured.NestedString(condition, "status")
		reason, _, _ := unstructured.NestedString(condition, "reason")
		message, _, _ := unstructured.NestedString(condition, "message")
		return status == "True", reason, message
	}
	return false, "Ready condition is absent", ""
}

// ensureCertManagerWebhookConfigurations bootstraps the webhook objects
// before TLS readiness is reported. This gives cert-manager cainjector an
// object to patch while keeping caBundle outside the operator's ownership.
func (r *KubernautReconciler) ensureCertManagerWebhookConfigurations(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	if err := r.ensureWebhookConfiguration(ctx, kn, resources.MutatingWebhookConfigurationWithCertManagerInjection(kn)); err != nil {
		return fmt.Errorf("ensuring cert-manager MutatingWebhookConfiguration: %w", err)
	}
	if err := r.ensureWebhookConfiguration(ctx, kn, resources.ValidatingWebhookConfigurationWithCertManagerInjection(kn)); err != nil {
		return fmt.Errorf("ensuring cert-manager ValidatingWebhookConfiguration: %w", err)
	}
	return nil
}

func (r *KubernautReconciler) ensureManualWebhookConfigurations(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	mwc := resources.MutatingWebhookConfiguration(kn)
	delete(mwc.Annotations, resources.OCPServiceCAInjectAnnotation)
	if err := r.ensureWebhookConfiguration(ctx, kn, mwc); err != nil {
		return fmt.Errorf("ensuring manual MutatingWebhookConfiguration: %w", err)
	}
	vwc := resources.ValidatingWebhookConfiguration(kn)
	delete(vwc.Annotations, resources.OCPServiceCAInjectAnnotation)
	if err := r.ensureWebhookConfiguration(ctx, kn, vwc); err != nil {
		return fmt.Errorf("ensuring manual ValidatingWebhookConfiguration: %w", err)
	}
	return nil
}

func (r *KubernautReconciler) validateWebhookCABundles(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	mwc := &admissionregistrationv1.MutatingWebhookConfiguration{}
	if err := r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-mutating"}, mwc); err != nil {
		return fmt.Errorf("reading AuthWebhook MutatingWebhookConfiguration for CA injection: %w", err)
	}
	if err := webhookCABundleReadyMutating(mwc.Webhooks); err != nil {
		return fmt.Errorf("AuthWebhook MutatingWebhookConfiguration CA bundle is not ready: %w", err)
	}
	vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
	if err := r.Get(ctx, client.ObjectKey{Name: kn.Namespace + "-authwebhook-validating"}, vwc); err != nil {
		return fmt.Errorf("reading AuthWebhook ValidatingWebhookConfiguration for CA injection: %w", err)
	}
	if err := webhookCABundleReadyValidating(vwc.Webhooks); err != nil {
		return fmt.Errorf("AuthWebhook ValidatingWebhookConfiguration CA bundle is not ready: %w", err)
	}
	return nil
}

func webhookCABundleReadyMutating(webhooks []admissionregistrationv1.MutatingWebhook) error {
	if len(webhooks) == 0 {
		return fmt.Errorf("no webhook entries exist")
	}
	for index, webhook := range webhooks {
		if len(webhook.ClientConfig.CABundle) == 0 {
			return fmt.Errorf("webhook %d has an empty caBundle", index)
		}
	}
	return nil
}

func webhookCABundleReadyValidating(webhooks []admissionregistrationv1.ValidatingWebhook) error {
	if len(webhooks) == 0 {
		return fmt.Errorf("no webhook entries exist")
	}
	for index, webhook := range webhooks {
		if len(webhook.ClientConfig.CABundle) == 0 {
			return fmt.Errorf("webhook %d has an empty caBundle", index)
		}
	}
	return nil
}

func (r *KubernautReconciler) readRuntimeTLSCA(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
) (*corev1.Secret, error) {
	if material.InternalCAConfigMapName != "" {
		configMap := &corev1.ConfigMap{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: material.InternalCAConfigMapName}, configMap); err != nil {
			return nil, fmt.Errorf("reading runtime TLS CA ConfigMap %q: %w", material.InternalCAConfigMapName, err)
		}
		caPEM := configMap.Data["ca.crt"]
		if caPEM == "" {
			caPEM = configMap.Data["service-ca.crt"]
		}
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: material.InternalCAConfigMapName, Namespace: kn.Namespace},
			Data:       map[string][]byte{"ca.crt": []byte(caPEM)},
		}, nil
	}
	ca := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kn.Namespace, Name: material.InternalCASecretName}, ca); err != nil {
		return nil, fmt.Errorf("reading runtime TLS CA secret %q: %w", material.InternalCASecretName, err)
	}
	return ca, nil
}

func (r *KubernautReconciler) ensureTLSConfigMapsForMaterial(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	material resources.TLSMaterial,
	caBundle []byte,
) error {
	if r.ensureTLSConfigMapsOverride != nil {
		return r.ensureTLSConfigMapsOverride(ctx, kn, material, caBundle)
	}
	if material.Source == resources.TLSMaterialSourceServiceCA {
		return nil
	}
	return r.ensureGenericTLSConfigMaps(ctx, kn, caBundle)
}

func (r *KubernautReconciler) ensureGenericTLSConfigMaps(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, caBundle []byte) error {
	// Manual mode deliberately uses the administrator-owned
	// inter-service-ca ConfigMap as-is. Creating a derived ConfigMap with the
	// same stable name would adopt and overwrite user-managed trust material.
	if kn.Spec.TLS.Mode == kubernautv1alpha2.TLSModeManual {
		return nil
	}
	if len(caBundle) == 0 {
		return fmt.Errorf("generic runtime TLS CA bundle is empty")
	}
	configMaps := resources.GenericTLSConfigMaps(kn, caBundle)
	for _, configMap := range configMaps {
		if err := r.ensureNamespaced(ctx, kn, configMap); err != nil {
			return fmt.Errorf("ensuring generic TLS ConfigMap %s: %w", configMap.Name, err)
		}
	}
	return nil
}

type certManagerIssuerReference struct {
	name  string
	kind  string
	group string
}

// ensureCertManagerTLSResources creates the operator-owned cert-manager
// Issuer/Certificate resources for Helm-compatible cert-manager mode. It does
// not create, update, or delete the output Secrets; those remain cert-manager's
// ownership boundary.
func (r *KubernautReconciler) ensureCertManagerTLSResources(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	if !resources.CertManagerTLSProvisioningEnabled(kn) {
		return nil
	}
	issuerRef, err := r.resolveCertManagerIssuer(ctx, kn)
	if err != nil {
		return err
	}
	if !r.hasCRD(ctx, "certificates.cert-manager.io") {
		return fmt.Errorf("cert-manager api is not installed: certificates")
	}

	desiredKn := kn.DeepCopy()
	desiredKn.Spec.TLS.CertManager.IssuerRef = kubernautv1alpha2.TLSIssuerRef{
		Name:  issuerRef.name,
		Kind:  issuerRef.kind,
		Group: issuerRef.group,
	}

	return r.ensureCertManagerDesiredTLSResources(ctx, kn, desiredKn)
}

func (r *KubernautReconciler) ensureCertManagerDesiredTLSResources(ctx context.Context, kn, desiredKn *kubernautv1alpha2.Kubernaut) error {
	objects, err := resources.CertManagerTLSResources(desiredKn)
	if err != nil {
		return fmt.Errorf("building cert-manager TLS resources: %w", err)
	}
	for _, object := range objects {
		if err := r.ensureCertManagerResource(ctx, kn, object); err != nil {
			return fmt.Errorf("ensuring cert-manager %s %q: %w", object.GetKind(), object.GetName(), err)
		}
	}
	return nil
}

// ensureCertManagerResource preserves cert-manager annotations and status
// metadata when reconciling an existing resource. This is intentionally not
// the generic ensureResource path: cert-manager adds transient annotations
// while it issues and renews Certificates, and the operator must not erase
// them on its next reconcile.
func (r *KubernautReconciler) ensureCertManagerResource(
	ctx context.Context,
	kn *kubernautv1alpha2.Kubernaut,
	desired *unstructured.Unstructured,
) error {
	if err := resources.SetOwnerReference(kn, desired, r.Scheme); err != nil {
		return err
	}
	resources.StampOwnership(kn, desired)
	setHashAnnotation(desired, resources.SpecHash(desired))

	live := &unstructured.Unstructured{}
	live.SetAPIVersion(desired.GetAPIVersion())
	live.SetKind(desired.GetKind())
	key := client.ObjectKey{Name: desired.GetName(), Namespace: desired.GetNamespace()}
	if err := r.Get(ctx, key, live); apierrors.IsNotFound(err) {
		created, createErr := r.createOrReadExisting(ctx, desired, live, key)
		if createErr != nil {
			return createErr
		}
		if created {
			r.resourceLogger(ctx, kn, desired).Info("resource created")
			return nil
		}
	} else if err != nil {
		return fmt.Errorf("getting %s: %w", key, err)
	}
	if err := r.checkResourceOwnership(ctx, kn, live, true); err != nil {
		return err
	}
	if live.GetAnnotations()[resources.AnnotationSpecHash] == desired.GetAnnotations()[resources.AnnotationSpecHash] && ownershipMetadataMatches(desired, live) {
		return nil
	}

	desired.SetResourceVersion(live.GetResourceVersion())
	desired.SetLabels(mergeStringMap(live.GetLabels(), desired.GetLabels()))
	desired.SetAnnotations(mergeStringMap(live.GetAnnotations(), desired.GetAnnotations()))
	desired.SetFinalizers(mergeStringSlice(live.GetFinalizers(), desired.GetFinalizers()))
	if err := r.Update(ctx, desired); err != nil {
		r.resourceLogger(ctx, kn, desired).Error(err, "cert-manager resource update failed")
		return fmt.Errorf("updating cert-manager resource %s: %w", key, err)
	}
	r.resourceLogger(ctx, kn, desired).Info("resource updated")
	return nil
}

func mergeStringMap(existing, desired map[string]string) map[string]string {
	merged := make(map[string]string, len(existing)+len(desired))
	for key, value := range existing {
		merged[key] = value
	}
	for key, value := range desired {
		merged[key] = value
	}
	return merged
}

func mergeStringSlice(existing, desired []string) []string {
	if len(existing) == 0 && len(desired) == 0 {
		return nil
	}
	merged := make([]string, 0, len(existing)+len(desired))
	seen := make(map[string]struct{}, len(existing)+len(desired))
	for _, values := range [][]string{existing, desired} {
		for _, value := range values {
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			merged = append(merged, value)
		}
	}
	return merged
}

func (r *KubernautReconciler) validateCertManagerIssuer(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) error {
	_, err := r.resolveCertManagerIssuer(ctx, kn)
	return err
}

func (r *KubernautReconciler) resolveCertManagerIssuer(ctx context.Context, kn *kubernautv1alpha2.Kubernaut) (certManagerIssuerReference, error) {
	cfg := kn.Spec.TLS.CertManager
	if cfg == nil {
		return certManagerIssuerReference{}, fmt.Errorf("tls.certManager is required")
	}
	issuerConfig := cfg.EffectiveIssuerRef()
	group := issuerConfig.Group
	if group == "" {
		group = "cert-manager.io"
	}
	kind := issuerConfig.Kind
	if kind == "" {
		kind = certManagerClusterIssuerKind
	}
	if kind != certManagerIssuerKind && kind != certManagerClusterIssuerKind {
		return certManagerIssuerReference{}, fmt.Errorf("tls.certManager.issuer.kind %q is unsupported", kind)
	}
	plural := "issuers"
	if kind == certManagerClusterIssuerKind {
		plural = "clusterissuers"
	}
	if !r.hasCRD(ctx, plural+"."+group) {
		return certManagerIssuerReference{}, fmt.Errorf("cert-manager api is not installed: %s", group)
	}

	name := issuerConfig.Name
	var err error
	if name == "" {
		name, err = r.selectSingleCertManagerIssuer(ctx, kn, group, kind)
		if err != nil {
			return certManagerIssuerReference{}, err
		}
	}
	issuer := &unstructured.Unstructured{}
	issuer.SetAPIVersion(group + "/v1")
	issuer.SetKind(kind)
	key := client.ObjectKey{Name: name}
	if kind != certManagerClusterIssuerKind {
		key.Namespace = kn.Namespace
	}
	if err := r.Get(ctx, key, issuer); err != nil {
		return certManagerIssuerReference{}, fmt.Errorf("reading cert-manager %s %q: %w", kind, name, err)
	}
	return certManagerIssuerReference{name: name, kind: kind, group: group}, nil
}

func (r *KubernautReconciler) selectSingleCertManagerIssuer(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, group, kind string) (string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(group + "/v1")
	list.SetKind(kind + "List")
	var options []client.ListOption
	if kind == certManagerIssuerKind {
		options = append(options, client.InNamespace(kn.Namespace))
	}
	if err := r.List(ctx, list, options...); err != nil {
		return "", fmt.Errorf("listing cert-manager %s resources: %w", kind, err)
	}
	// Provisioning adds internal bootstrap Issuers to this same namespace.
	// They are not external issuer candidates. Names/labels alone are not proof:
	// require both an expected generated identity and current-UID control.
	// See docs/design/PR-515-AUDIT-REMEDIATION.md (issuer selection regression).
	internalNames := make(map[string]struct{}, 2)
	if kind == certManagerIssuerKind && group == "cert-manager.io" {
		for _, name := range resources.CertManagerBootstrapIssuerNames(kn) {
			internalNames[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(list.Items))
	for index := range list.Items {
		object := &list.Items[index]
		_, expectedIdentity := internalNames[object.GetName()]
		if expectedIdentity && currentCertManagerIssuerController(kn, object) {
			continue
		}
		names = append(names, object.GetName())
	}
	if len(names) == 0 {
		return "", fmt.Errorf("no cert-manager %s found for automatic issuer selection", kind)
	}
	if len(names) > 1 {
		return "", fmt.Errorf("multiple cert-manager %s resources found; set tls.certManager.issuer.name", kind)
	}
	return names[0], nil
}

func currentCertManagerIssuerController(kn *kubernautv1alpha2.Kubernaut, object *unstructured.Unstructured) bool {
	owner := metav1.GetControllerOf(object)
	return owner != nil && kn.UID != "" && owner.UID == kn.UID &&
		owner.APIVersion == kubernautv1alpha2.GroupVersion.String() && owner.Kind == "Kubernaut" && owner.Name == kn.Name
}

func (r *KubernautReconciler) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// hasCRD checks if a CRD with the given name exists in the cluster.
func (r *KubernautReconciler) hasCRD(ctx context.Context, crdName string) bool {
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	if err := r.Get(ctx, client.ObjectKey{Name: crdName}, crd); err != nil {
		return false
	}
	return true
}

// ensureNamespaced creates or updates a namespaced resource, setting the
// Kubernaut CR as owner for garbage collection.
func (r *KubernautReconciler) ensureNamespaced(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, obj client.Object) error {
	_, err := r.ensureNamespacedChanged(ctx, kn, obj)
	return err
}

func (r *KubernautReconciler) ensureNamespacedChanged(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, obj client.Object) (bool, error) {
	if err := resources.SetOwnerReference(kn, obj, r.Scheme); err != nil {
		return false, err
	}
	return r.ensureResourceChanged(ctx, kn, obj)
}

// ensureUnowned creates or updates a resource without setting an owner
// reference. Used for cluster-scoped resources (ClusterRoles, CRBs, webhooks)
// and cross-namespace resources (workflow Roles/RoleBindings) where
// OwnerReferences cannot be used. Cleanup is handled by the finalizer.
func (r *KubernautReconciler) ensureUnowned(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, obj client.Object) error {
	return r.ensureResource(ctx, kn, obj)
}

// ensureResource is the shared create-or-update implementation for both
// namespaced and cluster-scoped resources. It stamps a spec-hash annotation
// on the desired object and compares it with the live object to skip
// unnecessary API server writes. AlreadyExists on Create is handled by
// falling through to the update path.
//
// When the spec-hash annotation matches (no spec change), ensureResource
// additionally checks for content drift on managed RBAC objects, Services,
// and the API Frontend Deployment — detecting external modifications that
// preserved the annotation but altered reconciled fields.
func (r *KubernautReconciler) ensureResource(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, obj client.Object) error {
	_, err := r.ensureResourceChanged(ctx, kn, obj)
	return err
}

// ensureResourceChanged creates or updates a managed resource and reports
// whether the API server object changed.
func (r *KubernautReconciler) ensureResourceChanged(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, obj client.Object) (bool, error) {
	resources.StampOwnership(kn, obj)
	desiredHash := resources.SpecHash(obj)
	setHashAnnotation(obj, desiredHash)

	existing := obj.DeepCopyObject().(client.Object)
	key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	err := r.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		created, err := r.createOrReadExisting(ctx, obj, existing, key)
		if err != nil {
			return false, err
		}
		if created {
			r.resourceLogger(ctx, kn, obj).Info("resource created")
			return true, nil
		}
	} else if err != nil {
		return false, fmt.Errorf("getting %s: %w", key, err)
	}

	if err := r.checkResourceOwnership(ctx, kn, existing, metav1.GetControllerOf(obj) != nil); err != nil {
		return false, err
	}
	if roleBindingRoleRefChanged(obj, existing) {
		bindingKind := "RoleBinding"
		if _, ok := obj.(*rbacv1.ClusterRoleBinding); ok {
			bindingKind = "ClusterRoleBinding"
		}
		if err := r.deleteObservedResource(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("deleting immutable %s %s: %w", bindingKind, key, err)
		}
		if err := r.Create(ctx, obj); err != nil {
			return false, fmt.Errorf("recreating immutable %s %s: %w", bindingKind, key, err)
		}
		r.resourceLogger(ctx, kn, obj).Info("immutable RBAC binding recreated")
		return true, nil
	}
	if existing.GetAnnotations()[resources.AnnotationSpecHash] == desiredHash && !contentDrifted(obj, existing) && ownershipMetadataMatches(obj, existing) {
		return false, nil
	}

	preserveResourceFields(obj, existing)
	if err := r.Update(ctx, obj); err != nil {
		r.resourceLogger(ctx, kn, obj).Error(err, "resource update failed")
		return false, fmt.Errorf("updating %s: %w", key, err)
	}
	r.resourceLogger(ctx, kn, obj).Info("resource updated")
	return true, nil
}

// createOrReadExisting attempts to Create obj. If Create raced with another
// writer (AlreadyExists), it re-Gets the now-existing object into existing
// so the caller's update-or-skip comparison has current state to work with.
// created is true when Create succeeded and no further action is needed.
func (r *KubernautReconciler) createOrReadExisting(ctx context.Context, obj, existing client.Object, key types.NamespacedName) (bool, error) {
	if err := r.Create(ctx, obj); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		if err := r.ownershipReader().Get(ctx, key, existing); err != nil {
			return false, fmt.Errorf("getting %s after AlreadyExists: %w", key, err)
		}
		return false, nil
	}
	return true, nil
}

// contentDrifted performs a targeted comparison of operator-managed content
// for types that are susceptible to external data modification without
// annotation changes (e.g., ConfigMaps edited by users or tooling).
//
// Only keys present in the desired object are compared; extra keys in the
// live object (e.g., OCP-injected service-ca.crt) are ignored to prevent
// false positives. Services compare normalized operator-owned fields rather
// than allocated addressing. See docs/design/PR-515-AUDIT-REMEDIATION.md.
func contentDrifted(desired, existing client.Object) bool {
	if drifted, handled := rbacContentDrifted(desired, existing); handled {
		return drifted
	}
	if desiredDeployment, ok := desired.(*appsv1.Deployment); ok {
		existingDeployment, sameType := existing.(*appsv1.Deployment)
		if !sameType || desiredDeployment.Labels["app"] != resources.ComponentAPIFrontend {
			return false
		}
		return !equality.Semantic.DeepEqual(desiredDeployment.Spec.Replicas, existingDeployment.Spec.Replicas) ||
			!equality.Semantic.DeepEqual(desiredDeployment.Spec.Strategy, existingDeployment.Spec.Strategy)
	}
	if desiredService, ok := desired.(*corev1.Service); ok {
		existingService, sameType := existing.(*corev1.Service)
		return sameType && !equality.Semantic.DeepEqual(ownedServiceSpec(desiredService), ownedServiceSpec(existingService))
	}
	desiredCM, ok := desired.(*corev1.ConfigMap)
	if !ok {
		return false
	}
	existingCM, ok := existing.(*corev1.ConfigMap)
	if !ok {
		return false
	}

	for key, val := range desiredCM.Data {
		if existingCM.Data[key] != val {
			return true
		}
	}

	for key, val := range desiredCM.BinaryData {
		existingVal, exists := existingCM.BinaryData[key]
		if !exists || !bytes.Equal(val, existingVal) {
			return true
		}
	}

	return false
}

// rbacContentDrifted compares managed fields for RBAC objects while leaving
// immutable RoleBinding and ClusterRoleBinding RoleRef handling to the
// recreate path.
func rbacContentDrifted(desired, existing client.Object) (bool, bool) {
	switch desiredObject := desired.(type) {
	case *rbacv1.Role:
		existingObject, sameType := existing.(*rbacv1.Role)
		if !sameType {
			return false, true
		}
		return !equality.Semantic.DeepEqual(desiredObject.Rules, existingObject.Rules), true
	case *rbacv1.ClusterRole:
		existingObject, sameType := existing.(*rbacv1.ClusterRole)
		if !sameType {
			return false, true
		}
		return !equality.Semantic.DeepEqual(desiredObject.Rules, existingObject.Rules) ||
			!equality.Semantic.DeepEqual(desiredObject.AggregationRule, existingObject.AggregationRule), true
	case *rbacv1.RoleBinding:
		existingObject, sameType := existing.(*rbacv1.RoleBinding)
		if !sameType {
			return false, true
		}
		return !equality.Semantic.DeepEqual(desiredObject.RoleRef, existingObject.RoleRef) ||
			!equality.Semantic.DeepEqual(desiredObject.Subjects, existingObject.Subjects), true
	case *rbacv1.ClusterRoleBinding:
		existingObject, sameType := existing.(*rbacv1.ClusterRoleBinding)
		if !sameType {
			return false, true
		}
		return !equality.Semantic.DeepEqual(desiredObject.RoleRef, existingObject.RoleRef) ||
			!equality.Semantic.DeepEqual(desiredObject.Subjects, existingObject.Subjects), true
	default:
		return false, false
	}
}

// roleBindingRoleRefChanged reports immutable RoleRef drift that requires a
// managed RoleBinding or ClusterRoleBinding to be deleted and recreated rather
// than updated in place. Ownership is checked by the caller first.
func roleBindingRoleRefChanged(desired, existing client.Object) bool {
	switch desiredBinding := desired.(type) {
	case *rbacv1.RoleBinding:
		existingBinding, sameType := existing.(*rbacv1.RoleBinding)
		return sameType && !equality.Semantic.DeepEqual(desiredBinding.RoleRef, existingBinding.RoleRef)
	case *rbacv1.ClusterRoleBinding:
		existingBinding, sameType := existing.(*rbacv1.ClusterRoleBinding)
		return sameType && !equality.Semantic.DeepEqual(desiredBinding.RoleRef, existingBinding.RoleRef)
	default:
		return false
	}
}

func ownedServiceSpec(service *corev1.Service) corev1.ServiceSpec {
	spec := corev1.ServiceSpec{
		Selector: service.Spec.Selector, Ports: append([]corev1.ServicePort(nil), service.Spec.Ports...),
		Type: service.Spec.Type, SessionAffinity: service.Spec.SessionAffinity,
		ExternalName: service.Spec.ExternalName, PublishNotReadyAddresses: service.Spec.PublishNotReadyAddresses,
	}
	if spec.Type == "" {
		spec.Type = corev1.ServiceTypeClusterIP
	}
	if spec.SessionAffinity == "" {
		spec.SessionAffinity = corev1.ServiceAffinityNone
	}
	for index := range spec.Ports {
		port := &spec.Ports[index]
		port.NodePort = 0 // allocated by the API, not managed by these builders
		if port.Protocol == "" {
			port.Protocol = corev1.ProtocolTCP
		}
	}
	return spec
}

func preserveServiceFields(desired, existing *corev1.Service) {
	owned := ownedServiceSpec(desired)
	live := existing.Spec.DeepCopy()
	live.Selector, live.Ports, live.Type = owned.Selector, owned.Ports, owned.Type
	live.SessionAffinity = owned.SessionAffinity
	live.ExternalName, live.PublishNotReadyAddresses = owned.ExternalName, owned.PublishNotReadyAddresses
	if live.Type == corev1.ServiceTypeClusterIP {
		live.ExternalTrafficPolicy = ""
		live.HealthCheckNodePort = 0
		live.LoadBalancerClass = nil
		live.AllocateLoadBalancerNodePorts = nil
	}
	desired.Spec = *live
	annotations := maps.Clone(existing.Annotations)
	if annotations == nil {
		annotations = make(map[string]string, len(desired.Annotations))
	}
	delete(annotations, resources.OCPServingCertAnnotation)
	maps.Copy(annotations, desired.Annotations)
	desired.Annotations = annotations
	labels := maps.Clone(existing.Labels)
	if labels == nil {
		labels = make(map[string]string, len(desired.Labels))
	}
	maps.Copy(labels, desired.Labels)
	desired.Labels = labels
}

// preserveResourceFields carries server-owned fields into an update. Deployment
// preservation is intentionally limited to API Frontend so unrelated workload
// update behavior remains unchanged.
func preserveResourceFields(desired, existing client.Object) {
	desired.SetResourceVersion(existing.GetResourceVersion())
	switch desiredObject := desired.(type) {
	case *corev1.Service:
		if existingObject, ok := existing.(*corev1.Service); ok {
			preserveServiceFields(desiredObject, existingObject)
		}
	case *appsv1.Deployment:
		if existingObject, ok := existing.(*appsv1.Deployment); ok && desiredObject.Labels["app"] == resources.ComponentAPIFrontend {
			preserveDeploymentFields(desiredObject, existingObject)
		}
	}
}

// preserveDeploymentFields keeps live API Frontend metadata, finalizers, and
// API-defaulted fields when repairing hash-preserved replica or strategy drift.
func preserveDeploymentFields(desired, existing *appsv1.Deployment) {
	desired.SetFinalizers(append([]string(nil), existing.GetFinalizers()...))
	desired.Annotations = mergePreservedMetadata(existing.Annotations, desired.Annotations)
	desired.Labels = mergePreservedMetadata(existing.Labels, desired.Labels)
	desired.Spec.Template.Annotations = mergePreservedMetadata(existing.Spec.Template.Annotations, desired.Spec.Template.Annotations)
	desired.Spec.Template.Labels = mergePreservedMetadata(existing.Spec.Template.Labels, desired.Spec.Template.Labels)
	if desired.Spec.RevisionHistoryLimit == nil {
		desired.Spec.RevisionHistoryLimit = existing.Spec.RevisionHistoryLimit
	}
	if desired.Spec.ProgressDeadlineSeconds == nil {
		desired.Spec.ProgressDeadlineSeconds = existing.Spec.ProgressDeadlineSeconds
	}
}

// mergePreservedMetadata retains live metadata while allowing desired managed
// keys to override stale values.
func mergePreservedMetadata(existing, desired map[string]string) map[string]string {
	merged := maps.Clone(existing)
	if merged == nil {
		merged = make(map[string]string, len(desired))
	}
	maps.Copy(merged, desired)
	return merged
}

// setHashAnnotation merges the spec-hash annotation into the object's
// existing annotations without clobbering others.
// stampConfigMapHash looks up the component name from the Deployment's labels
// and stamps the corresponding ConfigMap content hash as a pod template
// annotation. This forces Kubernetes to roll out new pods when config changes.
func stampConfigMapHash(dep *appsv1.Deployment, cmHashes map[string]string) {
	component := dep.Spec.Template.Labels["app"]
	hashKey, ok := componentCMHashKey[component]
	if !ok {
		return
	}
	hash, ok := cmHashes[hashKey]
	if !ok {
		return
	}
	a := dep.Spec.Template.Annotations
	if a == nil {
		a = make(map[string]string, 1)
	}
	a[resources.AnnotationConfigMapHash] = hash
	dep.Spec.Template.Annotations = a
}

func setHashAnnotation(obj client.Object, hash string) {
	a := obj.GetAnnotations()
	if a == nil {
		a = make(map[string]string, 1)
	}
	a[resources.AnnotationSpecHash] = hash
	obj.SetAnnotations(a)
}

// createIfNotFound gets an existing resource into `existing`; if not found it
// sets an owner reference and creates `desired`. Returns (true, nil) when
// a create occurred, (false, nil) when the resource already existed.
// AlreadyExists is re-read and authorized before using status or repairing metadata.
func (r *KubernautReconciler) createIfNotFound(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, desired, existing client.Object) (bool, error) {
	if err := resources.SetOwnerReference(kn, desired, r.Scheme); err != nil {
		return false, err
	}
	resources.StampOwnership(kn, desired)
	key := types.NamespacedName{Name: desired.GetName(), Namespace: desired.GetNamespace()}
	err := r.Get(ctx, key, existing)
	if apierrors.IsNotFound(err) {
		created, createErr := r.createOrReadExisting(ctx, desired, existing, key)
		if createErr != nil {
			return false, createErr
		}
		if created {
			r.resourceLogger(ctx, kn, desired).Info("resource created")
			return true, nil
		}
	} else if err != nil {
		return false, fmt.Errorf("getting %s: %w", key, err)
	}
	if err := r.checkResourceOwnership(ctx, kn, existing, true); err != nil {
		return false, err
	}
	if !ownershipMetadataMatches(desired, existing) {
		// Preserve immutable Job spec and observed status during reinstall repair.
		existing.SetOwnerReferences(desired.GetOwnerReferences())
		resources.StampOwnership(kn, existing)
		if err := r.Update(ctx, existing); err != nil {
			return false, fmt.Errorf("repairing migration ownership: %w", err)
		}
		r.resourceLogger(ctx, kn, existing).Info("resource ownership repaired")
	}
	return false, nil
}

// clearStaleServingCertErrors checks whether a Service with the OCP
// serving-cert annotation has stale generation-error annotations (e.g. after
// a service rename) and clears them so the service-CA controller retries
// certificate generation.
func (r *KubernautReconciler) clearStaleServingCertErrors(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, desired *corev1.Service) error {
	secretName, ok := desired.Annotations[resources.OCPServingCertAnnotation]
	if !ok || secretName == "" {
		return nil
	}

	live := &corev1.Service{}
	if err := r.Get(ctx, types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}, live); err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := r.checkResourceOwnership(ctx, kn, live, true); err != nil {
		return err
	}

	const errAnnotation = "service.beta.openshift.io/serving-cert-generation-error"
	const errNumAnnotation = "service.beta.openshift.io/serving-cert-generation-error-num"
	const alphaErrAnnotation = "service.alpha.openshift.io/serving-cert-generation-error"
	const alphaErrNumAnnotation = "service.alpha.openshift.io/serving-cert-generation-error-num"

	annotations := live.GetAnnotations()
	if annotations[errAnnotation] == "" && annotations[alphaErrAnnotation] == "" {
		return nil
	}

	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: desired.Namespace}, secret)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	log := logf.FromContext(ctx)
	log.Info("clearing stale serving-cert error annotations", "service", desired.Name, "secret", secretName)

	delete(annotations, errAnnotation)
	delete(annotations, errNumAnnotation)
	delete(annotations, alphaErrAnnotation)
	delete(annotations, alphaErrNumAnnotation)
	live.SetAnnotations(annotations)
	return r.Update(ctx, live)
}

func (r *KubernautReconciler) deleteIfExists(ctx context.Context, kn *kubernautv1alpha2.Kubernaut, obj client.Object) error {
	live := obj.DeepCopyObject().(client.Object)
	err := r.ownershipReader().Get(ctx, client.ObjectKeyFromObject(obj), live)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		r.resourceLogger(ctx, kn, obj).Error(err, "reading resource for deletion failed")
		return fmt.Errorf("reading resource for deletion: %w", err)
	}
	if err := resources.ResourceOwnershipError(kn, live, live.GetNamespace() != "" && live.GetNamespace() == kn.Namespace); err != nil {
		conflict := r.reportOwnershipConflict(ctx, kn, live, err)
		r.resourceLogger(ctx, kn, live).Info("resource preserved outside ownership contract", "ownershipError", conflict.Error())
		return nil //nolint:nilerr // a diagnosed ownership denial is a successful preservation, not a cleanup failure
	}
	if err := r.deleteObservedResource(ctx, live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		r.resourceLogger(ctx, kn, live).Error(err, "resource deletion failed")
		return fmt.Errorf("deleting resource: %w", err)
	}
	r.resourceLogger(ctx, kn, live).Info("resource deleted")
	return nil
}

// SetupWithManager sets up the controller with the Manager.
// Owns() watches trigger reconciliation when owned child resources change.
// Cluster-scoped resources (ClusterRoles, CRBs, webhook configs) cannot be
// owned, so inventory source/binding watches supplement the periodic requeue
// timer for drift detection.
func (r *KubernautReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	if r.Scheme == nil {
		r.Scheme = mgr.GetScheme()
	}
	if r.RestCfg == nil {
		r.RestCfg = mgr.GetConfig()
	}
	r.Recorder = mgr.GetEventRecorder("kubernaut-controller")
	r.APIReader = mgr.GetAPIReader()
	if r.now == nil {
		r.now = time.Now
	}
	rl := workqueue.NewTypedMaxOfRateLimiter(
		workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](5*time.Second, 5*time.Minute),
		&workqueue.TypedBucketRateLimiter[reconcile.Request]{Limiter: rate.NewLimiter(rate.Limit(10), 100)},
	)
	b := ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 1,
			RateLimiter:             rl,
		}).
		For(&kubernautv1alpha2.Kubernaut{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&corev1.ConfigMap{}).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.telemetryAmbientConfigMapToKubernaut)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.precreatedConfigurationToKubernaut)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.auditHashKeyStateToKubernaut)).
		Owns(&corev1.ServiceAccount{}).
		Owns(&corev1.Secret{}).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.telemetrySecretToKubernaut)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.fleetTrustSecretToKubernaut)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.precreatedConfigurationToKubernaut)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.auditHashKeySecretToKubernaut)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.dataStorageSigningSecretToKubernaut)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.byoDependencySecretToKubernaut)).
		Owns(&batchv1.Job{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Watches(&rbacv1.ClusterRole{}, handler.EnqueueRequestsFromMapFunc(r.inventorySourceClusterRoleToKubernaut)).
		Watches(&rbacv1.ClusterRoleBinding{}, handler.EnqueueRequestsFromMapFunc(r.inventoryBindingToKubernaut)).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{})
	if openShiftAPIServerWatchSupported(mgr.GetRESTMapper()) {
		b = b.Watches(&configv1.APIServer{},
			handler.EnqueueRequestsFromMapFunc(r.apiServerToKubernaut))
	}

	mapper := mgr.GetRESTMapper()
	if monitoringResourceSupported(mapper, "ServiceMonitor") {
		b = b.Owns(&monitoringv1.ServiceMonitor{})
	}
	if monitoringResourceSupported(mapper, "PrometheusRule") {
		b = b.Owns(&monitoringv1.PrometheusRule{})
	}
	if monitoringResourceSupported(mapper, "AlertmanagerConfig") {
		b = b.Owns(&monitoringv1alpha1.AlertmanagerConfig{})
	}

	return b.Named("kubernaut").
		Complete(r)
}

// inventorySourceClusterRoleToKubernaut maps changes to explicitly configured
// additional Gateway source roles. The source role itself is not owned by the
// operator, so a direct watch closes the normal role-drift window while the
// running-phase requeue remains the backstop.
func (r *KubernautReconciler) inventorySourceClusterRoleToKubernaut(ctx context.Context, object client.Object) []reconcile.Request {
	if object == nil {
		return nil
	}
	instances := &kubernautv1alpha2.KubernautList{}
	if err := r.List(ctx, instances); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list Kubernaut resources for inventory source role event",
			"clusterRole", object.GetName())
		return nil
	}
	requests := make([]reconcile.Request, 0, len(instances.Items))
	for index := range instances.Items {
		kn := &instances.Items[index]
		if !kn.Spec.APIFrontendEnabled() || !slices.Contains(kn.Spec.AdditionalClusterRoles, object.GetName()) {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(kn)})
	}
	return requests
}

// inventoryBindingToKubernaut maps drift on the generated inventory binding
// back to its Kubernaut instance. The object may be a delete event, so the
// stable name is used instead of relying only on labels.
func (r *KubernautReconciler) inventoryBindingToKubernaut(ctx context.Context, object client.Object) []reconcile.Request {
	if object == nil {
		return nil
	}
	instances := &kubernautv1alpha2.KubernautList{}
	if err := r.List(ctx, instances); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list Kubernaut resources for inventory binding event",
			"clusterRoleBinding", object.GetName())
		return nil
	}
	requests := make([]reconcile.Request, 0, len(instances.Items))
	for index := range instances.Items {
		kn := &instances.Items[index]
		if object.GetName() != resources.APIFrontendInventoryReadClusterRoleBindingName(kn) {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(kn)})
	}
	return requests
}

// auditHashKeyStateToKubernaut maps changes to the persistent non-secret audit
// HMAC identity marker back to the singleton in the same namespace.
func (r *KubernautReconciler) auditHashKeyStateToKubernaut(ctx context.Context, object client.Object) []reconcile.Request {
	configMap, ok := object.(*corev1.ConfigMap)
	if !ok || configMap.Name != resources.DataStorageAuditHashKeyStateConfigMapName {
		return nil
	}
	return r.auditHashKeyRequests(ctx, configMap.Namespace, resources.DataStorageAuditHashKeyStateConfigMapName)
}

// auditHashKeySecretToKubernaut maps changes to either the generated or
// administrator-managed audit HMAC Secret. Secret contents are never logged.
func (r *KubernautReconciler) auditHashKeySecretToKubernaut(ctx context.Context, object client.Object) []reconcile.Request {
	secret, ok := object.(*corev1.Secret)
	if !ok {
		return nil
	}
	return r.auditHashKeyRequests(ctx, secret.Namespace, secret.Name)
}

func (r *KubernautReconciler) auditHashKeyRequests(ctx context.Context, namespace, name string) []reconcile.Request {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	instances := &kubernautv1alpha2.KubernautList{}
	if err := reader.List(ctx, instances, client.InNamespace(namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list Kubernaut resources for audit HMAC event", "namespace", namespace, "name", name)
		return nil
	}
	requests := make([]reconcile.Request, 0, len(instances.Items))
	for index := range instances.Items {
		kn := &instances.Items[index]
		ref := resources.DataStorageAuditHashKeyReferenceFor(kn)
		if ref.SecretName != name && name != resources.DataStorageAuditHashKeyStateConfigMapName {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(kn)})
	}
	return requests
}

// precreatedConfigurationToKubernaut maps changes to administrator-owned
// ConfigMaps and Secrets referenced by the singleton. Owns() cannot observe
// these objects because the operator deliberately does not adopt them.
func (r *KubernautReconciler) precreatedConfigurationToKubernaut(ctx context.Context, object client.Object) []reconcile.Request {
	if object == nil {
		return nil
	}
	var referenceKind precreatedReferenceKind
	switch object.(type) {
	case *corev1.ConfigMap:
		referenceKind = precreatedConfigMapReference
	case *corev1.Secret:
		referenceKind = precreatedSecretReference
	default:
		return nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	instances := &kubernautv1alpha2.KubernautList{}
	if err := reader.List(ctx, instances); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list Kubernaut resources for pre-created configuration event",
			"kind", string(referenceKind), "name", object.GetName(), "namespace", object.GetNamespace())
		return nil
	}
	requests := make([]reconcile.Request, 0, len(instances.Items))
	for index := range instances.Items {
		kn := &instances.Items[index]
		if kn.Namespace != object.GetNamespace() {
			continue
		}
		references, _ := precreatedConfigurationReferences(kn)
		for _, reference := range references {
			if reference.kind == referenceKind && reference.name == object.GetName() {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(kn)})
				break
			}
		}
	}
	return requests
}

func monitoringResourceSupported(mapper meta.RESTMapper, kind string) bool {
	if mapper == nil {
		return false
	}
	_, err := mapper.RESTMapping(schema.GroupKind{Group: "monitoring.coreos.com", Kind: kind})
	return err == nil
}

// openShiftAPIServerWatchSupported reports whether discovery exposes the
// OpenShift APIServer resource. Optional OpenShift watches must be registered
// only after discovery confirms the API exists; registering a typed watch
// unconditionally prevents the controller from starting on generic clusters.
func openShiftAPIServerWatchSupported(mapper meta.RESTMapper) bool {
	if mapper == nil {
		return false
	}

	_, err := mapper.RESTMapping(schema.GroupKind{
		Group: configv1.GroupName,
		Kind:  "APIServer",
	})
	return err == nil
}

// apiServerToKubernaut maps APIServer CR changes to the singleton Kubernaut
// reconcile request so that TLS profile changes trigger a config update.
func (r *KubernautReconciler) apiServerToKubernaut(ctx context.Context, _ client.Object) []reconcile.Request {
	list := &kubernautv1alpha2.KubernautList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, kn := range list.Items {
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: kn.Name, Namespace: kn.Namespace},
		})
	}
	return reqs
}

// monitoringObjectToKubernaut is retained as a no-op compatibility seam for
// focused controller tests. Standard NetworkPolicies do not depend on Service
// or EndpointSlice discovery; owned Service changes reconcile normally.
func (r *KubernautReconciler) monitoringObjectToKubernaut(ctx context.Context, object client.Object) []reconcile.Request {
	return nil
}
