package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

var (
	clusterClaimGVR = schema.GroupVersionResource{
		Group:    "hive.openshift.io",
		Version:  "v1",
		Resource: "clusterclaims",
	}
	clusterDeploymentGVR = schema.GroupVersionResource{
		Group:    "hive.openshift.io",
		Version:  "v1",
		Resource: "clusterdeployments",
	}
	clusterOperatorGVR = schema.GroupVersionResource{
		Group:    "config.openshift.io",
		Version:  "v1",
		Resource: "clusteroperators",
	}
	certificateGVR = schema.GroupVersionResource{
		Group:    "cert-manager.io",
		Version:  "v1",
		Resource: "certificates",
	}
	clusterPoolNamespace = "cluster-pools"
	keycloakRealmGVR = schema.GroupVersionResource{
		Group:    "keycloak.org",
		Version:  "v1alpha1",
		Resource: "keycloakrealms",
	}
	keycloakClientGVR = schema.GroupVersionResource{
		Group:    "keycloak.org",
		Version:  "v1alpha1",
		Resource: "keycloakclients",
	}
	keycloakUserGVR = schema.GroupVersionResource{
		Group:    "keycloak.org",
		Version:  "v1alpha1",
		Resource: "keycloakusers",
	}
)

const keycloakRealmTemplate = `apiVersion: keycloak.org/v1alpha1
kind: KeycloakRealm
metadata:
  name: $CLUSTER_NAME
  labels:
    realm: $CLUSTER_NAME
spec:
  instanceSelector:
    matchLabels:
      app: sso
  realm:
    id: $CLUSTER_NAME
    realm: $CLUSTER_NAME
    enabled: true
    sslRequired: external
    registrationAllowed: false
    loginWithEmailAllowed: true
    duplicateEmailsAllowed: false
    loginTheme: prelude
    roles:
      realm:
        - name: user
          description: "Default user role"
        - name: admin
          description: "Administrator role"
`

const keycloakClientTemplate = `apiVersion: keycloak.org/v1alpha1
kind: KeycloakClient
metadata:
  name: $CLUSTER_NAME-ocp-idp
spec:
  realmSelector:
    matchLabels:
      realm: $CLUSTER_NAME
  client:
    clientId: ocp-idp
    secret: $CLIENT_SECRET
    enabled: true
    clientAuthenticatorType: client-secret
    publicClient: false
    redirectUris:
      - "*"
    standardFlowEnabled: true
    directAccessGrantsEnabled: true
    serviceAccountsEnabled: true
    frontchannelLogout: false
    protocol: openid-connect
    protocolMappers:
      - name: username
        protocol: openid-connect
        protocolMapper: oidc-usermodel-property-mapper
        config:
          user.attribute: username
          claim.name: preferred_username
          id.token.claim: "true"
          access.token.claim: "true"
          userinfo.token.claim: "true"
          jsonType.label: "String"
      - name: email
        protocol: openid-connect
        protocolMapper: oidc-usermodel-property-mapper
        config:
          user.attribute: email
          claim.name: email
          id.token.claim: "true"
          access.token.claim: "true"
          userinfo.token.claim: "true"
          jsonType.label: "String"
      - name: full name
        protocol: openid-connect
        protocolMapper: oidc-full-name-mapper
        config:
          id.token.claim: "true"
          access.token.claim: "true"
          userinfo.token.claim: "true"
      - name: realm roles
        protocol: openid-connect
        protocolMapper: oidc-usermodel-realm-role-mapper
        config:
          claim.name: groups
          multivalued: "true"
          id.token.claim: "true"
          access.token.claim: "true"
          userinfo.token.claim: "true"
          jsonType.label: "String"
  serviceAccountRealmRoles:
    - manage-users
    - view-users
`

const keycloakPreludeUserTemplate = `apiVersion: keycloak.org/v1alpha1
kind: KeycloakUser
metadata:
  name: $CLUSTER_NAME-prelude
spec:
  realmSelector:
    matchLabels:
      realm: $CLUSTER_NAME
  user:
    username: prelude
    enabled: true
    emailVerified: true
    email: prelude@demo.redhat.com
    firstName: Prelude
    lastName: Demo
    credentials:
      - type: password
        value: $PRELUDE_PASSWORD
        temporary: false
    realmRoles:
      - admin
`

const keycloakAdminUserTemplate = `apiVersion: keycloak.org/v1alpha1
kind: KeycloakUser
metadata:
  name: $CLUSTER_NAME-admin
spec:
  realmSelector:
    matchLabels:
      realm: $CLUSTER_NAME
  user:
    username: admin
    enabled: true
    emailVerified: true
    email: admin@demo.redhat.com
    firstName: Admin
    lastName: Demo
    credentials:
      - type: password
        value: $CHANGEME
        temporary: false
    realmRoles:
      - user
`

var consoleGVR = schema.GroupVersionResource{
	Group:    "config.openshift.io",
	Version:  "v1",
	Resource: "consoles",
}

var oauthGVR = schema.GroupVersionResource{
	Group:    "config.openshift.io",
	Version:  "v1",
	Resource: "oauths",
}

var keycloakURL string
var keycloakClientSecret string
var preludeUserPassword string

func main() {
	clusterPool := flag.String("cluster-pool", os.Getenv("CLUSTER_POOL"), "ClusterPool name(s), comma-separated, to filter by (required)")
	flag.Parse()

	if *clusterPool == "" {
		log.Fatalf("--cluster-pool flag or CLUSTER_POOL environment variable is required")
	}

	// Parse the comma-separated pool list
	pools := make(map[string]bool)
	var poolList []string
	for _, p := range strings.Split(*clusterPool, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			pools[p] = true
			poolList = append(poolList, p)
		}
	}
	if len(poolList) == 0 {
		log.Fatalf("--cluster-pool flag or CLUSTER_POOL environment variable is required")
	}

	log.Printf("Cluster pool(s): %s", strings.Join(poolList, ", "))

	config, err := buildConfig()
	if err != nil {
		log.Fatalf("Error building kubeconfig: %v", err)
	}

	hubDynClient, err := dynamic.NewForConfig(config)
	if err != nil {
		log.Fatalf("Error creating dynamic client: %v", err)
	}

	hubClientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Fatalf("Error creating kubernetes client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle shutdown signals
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Printf("Received shutdown signal")
		cancel()
	}()

	go checkSignerExpiry(ctx, hubDynClient, hubClientset, pools)

	keycloakURL = os.Getenv("KEYCLOAK_URL")
	keycloakClientSecret = os.Getenv("KEYCLOAK_CLIENT_SECRET")
	preludeUserPassword = os.Getenv("PRELUDE_USER_PASSWORD")
	if keycloakURL != "" {
		if keycloakClientSecret == "" {
			log.Fatalf("KEYCLOAK_CLIENT_SECRET is required when KEYCLOAK_URL is set")
		}
		if preludeUserPassword == "" {
			log.Fatalf("PRELUDE_USER_PASSWORD is required when KEYCLOAK_URL is set")
		}
		log.Printf("SSO setup enabled (KEYCLOAK_URL=%s)", keycloakURL)
	} else {
		log.Printf("SSO setup disabled (KEYCLOAK_URL not set)")
	}

	reconcile(ctx, hubDynClient, hubClientset, pools)
	log.Printf("Cluster authenticator shutting down")
}

// reconcile continuously watches ClusterClaims and authenticates bound claims
// that haven't been processed yet.
func reconcile(ctx context.Context, hubDynClient dynamic.Interface, hubClientset kubernetes.Interface, pools map[string]bool) {
	for {
		if ctx.Err() != nil {
			return
		}

		processUnauthenticatedClaims(ctx, hubDynClient, hubClientset, pools)

		// Watch for ClusterClaim changes, then re-reconcile
		var timeoutSecs int64 = 30
		list, err := hubDynClient.Resource(clusterClaimGVR).Namespace(clusterPoolNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			log.Printf("Error listing ClusterClaims: %v", err)
			sleepOrDone(ctx, 10*time.Second)
			continue
		}

		watcher, err := hubDynClient.Resource(clusterClaimGVR).Namespace(clusterPoolNamespace).Watch(ctx, metav1.ListOptions{
			TimeoutSeconds:  &timeoutSecs,
			ResourceVersion: list.GetResourceVersion(),
		})
		if err != nil {
			log.Printf("Error watching ClusterClaims: %v", err)
			sleepOrDone(ctx, 10*time.Second)
			continue
		}

		for event := range watcher.ResultChan() {
			if event.Type == watch.Added || event.Type == watch.Modified {
				break
			}
		}
		watcher.Stop()
	}
}

// inFlight tracks claims currently being processed to avoid duplicate goroutines.
var inFlight sync.Map

// processUnauthenticatedClaims finds bound ClusterClaims without the
// prelude-auth=done label and launches a goroutine for each.
func processUnauthenticatedClaims(ctx context.Context, hubDynClient dynamic.Interface, hubClientset kubernetes.Interface, pools map[string]bool) {
	claims, err := hubDynClient.Resource(clusterClaimGVR).Namespace(clusterPoolNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Printf("Error listing ClusterClaims: %v", err)
		return
	}

	for _, claim := range claims.Items {
		if ctx.Err() != nil {
			return
		}

		if !claimMatchesPool(claim.Object, pools) {
			continue
		}

		// Check if already authenticated
		labels := claim.GetLabels()
		if labels != nil && labels["prelude-auth"] == "done" {
			continue
		}

		// Check if bound (has spec.namespace)
		clusterName := getSpecNamespace(claim.Object)
		if clusterName == "" {
			continue
		}

		claimName := claim.GetName()

		// Skip if already being processed
		if _, loaded := inFlight.LoadOrStore(claimName, true); loaded {
			continue
		}

		log.Printf("Processing unauthenticated claim %s (cluster: %s)", claimName, clusterName)

		go func(claimName, clusterName string) {
			defer inFlight.Delete(claimName)

			if err := authenticateCluster(ctx, hubDynClient, hubClientset, claimName, clusterName); err != nil {
				log.Printf("Error authenticating cluster %s (claim %s): %v", clusterName, claimName, err)
				return
			}

			if err := labelClaimAuthenticated(ctx, hubDynClient, claimName); err != nil {
				log.Printf("Error labeling claim %s as authenticated: %v", claimName, err)
				return
			}

			log.Printf("Successfully authenticated cluster %s (claim %s)", clusterName, claimName)
		}(claimName, clusterName)
	}
}

// authenticateCluster performs the full authentication flow for a spoke cluster.
func authenticateCluster(ctx context.Context, hubDynClient dynamic.Interface, hubClientset kubernetes.Interface, claimName, clusterName string) error {
	// Step 1: Get spoke admin kubeconfig from hub
	log.Printf("[%s] Getting ClusterDeployment", clusterName)
	cd, err := hubDynClient.Resource(clusterDeploymentGVR).Namespace(clusterName).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting ClusterDeployment: %w", err)
	}

	adminSecretName := getAdminKubeconfigSecretName(cd.Object)
	if adminSecretName == "" {
		return fmt.Errorf("could not find adminKubeconfigSecretRef in ClusterDeployment %s", clusterName)
	}
	log.Printf("[%s] Admin kubeconfig secret: %s", clusterName, adminSecretName)

	adminSecret, err := hubClientset.CoreV1().Secrets(clusterName).Get(ctx, adminSecretName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting admin kubeconfig secret: %w", err)
	}

	spokeKubeconfigData := extractKubeconfig(adminSecret)
	if spokeKubeconfigData == "" {
		return fmt.Errorf("admin kubeconfig secret %s has no kubeconfig data", adminSecretName)
	}

	spokeConfig, err := clientcmd.RESTConfigFromKubeConfig([]byte(spokeKubeconfigData))
	if err != nil {
		return fmt.Errorf("building spoke REST config: %w", err)
	}
	// The old admin kubeconfig has a stale CA cert that doesn't match the
	// cluster's new Let's Encrypt certificates, so skip TLS verification.
	// The whole purpose of this authenticator is to regenerate kubeconfigs
	// with the correct certs.
	spokeConfig.TLSClientConfig.Insecure = true
	spokeConfig.TLSClientConfig.CAData = nil
	spokeConfig.TLSClientConfig.CAFile = ""

	spokeDynClient, err := dynamic.NewForConfig(spokeConfig)
	if err != nil {
		return fmt.Errorf("creating spoke dynamic client: %w", err)
	}

	spokeClientset, err := kubernetes.NewForConfig(spokeConfig)
	if err != nil {
		return fmt.Errorf("creating spoke typed client: %w", err)
	}

	// Step 2: Create KeycloakRealm on hub (if SSO enabled)
	// Done before stability check so the authentication operator can find the realm
	if keycloakURL != "" {
		log.Printf("[%s] Creating KeycloakRealm", clusterName)
		if err := createKeycloakRealm(ctx, hubDynClient, hubClientset, clusterName, keycloakURL, keycloakClientSecret, preludeUserPassword); err != nil {
			log.Printf("Warning: [%s] SSO realm creation failed: %v", clusterName, err)
		}

		// Fix the spoke OAuth prelude IDP issuer before the stability check:
		// RH-SSO serves under /auth, so the provisioned root-less URL 404s and
		// leaves the authentication ClusterOperator degraded.
		if err := patchSpokeOAuthIssuer(ctx, spokeDynClient, clusterName, keycloakURL); err != nil {
			log.Printf("Warning: [%s] OAuth issuer patch failed: %v", clusterName, err)
		}
	}

	// Step 3: Wait for stable cluster
	log.Printf("[%s] Waiting for cluster to stabilize", clusterName)
	if err := waitForStableCluster(ctx, spokeDynClient, clusterName); err != nil {
		return fmt.Errorf("waiting for stable cluster: %w", err)
	}
	log.Printf("[%s] Cluster is stable", clusterName)

	// Step 3: Regenerate system:admin kubeconfig via CSR
	log.Printf("[%s] Regenerating system:admin kubeconfig", clusterName)
	adminKubeconfig, err := regenerateKubeconfig(ctx, spokeClientset, spokeConfig, "system:admin", "auth2kube-systemadmin-access", nil)
	if err != nil {
		return fmt.Errorf("regenerating system:admin kubeconfig: %w", err)
	}

	// Step 4: Update admin kubeconfig secret on hub
	log.Printf("[%s] Updating admin kubeconfig secret on hub", clusterName)
	adminSecret.Data["kubeconfig"] = []byte(adminKubeconfig)
	adminSecret.Data["raw-kubeconfig"] = []byte(adminKubeconfig)
	if _, err := hubClientset.CoreV1().Secrets(clusterName).Update(ctx, adminSecret, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("updating admin kubeconfig secret: %w", err)
	}

	// Step 5: Regenerate admin user kubeconfig via CSR
	log.Printf("[%s] Regenerating admin user kubeconfig", clusterName)
	userKubeconfig, err := regenerateKubeconfig(ctx, spokeClientset, spokeConfig, "admin", "auth2kube-admin-access", []string{"admin"})
	if err != nil {
		return fmt.Errorf("regenerating admin user kubeconfig: %w", err)
	}

	// Step 6: Create/update user kubeconfig secret on hub
	userSecretName := strings.Replace(adminSecretName, "-admin-kubeconfig", "-user-kubeconfig", 1)
	log.Printf("[%s] Creating/updating user kubeconfig secret %s on hub", clusterName, userSecretName)
	if err := createOrUpdateSecret(ctx, hubClientset, clusterName, userSecretName, userKubeconfig); err != nil {
		return fmt.Errorf("creating/updating user kubeconfig secret: %w", err)
	}

	// Step 7: Create spoke resources using the NEW system:admin kubeconfig
	log.Printf("[%s] Creating spoke resources", clusterName)
	newSpokeConfig, err := clientcmd.RESTConfigFromKubeConfig([]byte(adminKubeconfig))
	if err != nil {
		return fmt.Errorf("building new spoke REST config: %w", err)
	}
	newSpokeClientset, err := kubernetes.NewForConfig(newSpokeConfig)
	if err != nil {
		return fmt.Errorf("creating new spoke client: %w", err)
	}
	if err := createSpokeResources(ctx, newSpokeClientset, clusterName); err != nil {
		return fmt.Errorf("creating spoke resources: %w", err)
	}

	// Step 9: Patch spoke console for SSO logout redirect (if SSO enabled)
	if keycloakURL != "" {
		log.Printf("[%s] Patching spoke console for SSO logout", clusterName)
		newSpokeDynClient, err := dynamic.NewForConfig(newSpokeConfig)
		if err != nil {
			log.Printf("Warning: [%s] creating spoke dynamic client: %v", clusterName, err)
		} else if err := patchSpokeConsoleLogout(ctx, newSpokeDynClient, clusterName, keycloakURL); err != nil {
			log.Printf("Warning: [%s] console logout patch failed: %v", clusterName, err)
		}
	}

	return nil
}

// waitForStableCluster waits for all ClusterOperators to be stable for a
// minimum period, equivalent to: oc adm wait-for-stable-cluster --minimum-stable-period=60s --timeout=30m
func waitForStableCluster(ctx context.Context, spokeDynClient dynamic.Interface, clusterName string) error {
	timeout := 30 * time.Minute
	stablePeriod := 60 * time.Second
	unreachableTimeout := 1 * time.Minute
	deadline := time.Now().Add(timeout)

	var stableSince *time.Time
	var unreachableSince *time.Time
	everReached := false

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for cluster %s to stabilize after %v", clusterName, timeout)
		}

		opsStable, err := areClusterOperatorsStable(ctx, spokeDynClient, clusterName)
		if err != nil {
			log.Printf("[%s] Error checking cluster stability: %v", clusterName, err)
			stableSince = nil
			if !everReached {
				now := time.Now()
				if unreachableSince == nil {
					unreachableSince = &now
				} else if time.Since(*unreachableSince) >= unreachableTimeout {
					return fmt.Errorf("cluster %s unreachable for %v, skipping to retry later", clusterName, unreachableTimeout)
				}
			}
			sleepOrDone(ctx, 10*time.Second)
			continue
		}
		everReached = true
		unreachableSince = nil

		certsReady := areCertificatesReady(ctx, spokeDynClient, clusterName)
		stable := opsStable && certsReady

		if stable {
			now := time.Now()
			if stableSince == nil {
				stableSince = &now
				log.Printf("[%s] Cluster stable (operators + certs), waiting for %v stable period", clusterName, stablePeriod)
			}
			if time.Since(*stableSince) >= stablePeriod {
				return nil
			}
		} else {
			if stableSince != nil {
				log.Printf("[%s] Cluster became unstable, resetting stable period", clusterName)
			}
			stableSince = nil
		}

		sleepOrDone(ctx, 10*time.Second)
	}
}

// areClusterOperatorsStable checks if all ClusterOperators have
// Available=True, Progressing=False, Degraded=False.
func areClusterOperatorsStable(ctx context.Context, spokeDynClient dynamic.Interface, clusterName string) (bool, error) {
	list, err := spokeDynClient.Resource(clusterOperatorGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("listing ClusterOperators: %w", err)
	}

	if len(list.Items) == 0 {
		log.Printf("[%s] No ClusterOperators found", clusterName)
		return false, nil
	}

	allStable := true
	for _, co := range list.Items {
		name := co.GetName()
		status, ok := co.Object["status"].(map[string]interface{})
		if !ok {
			log.Printf("[%s] ClusterOperator %s has no status", clusterName, name)
			allStable = false
			continue
		}
		conditions, ok := status["conditions"].([]interface{})
		if !ok {
			log.Printf("[%s] ClusterOperator %s has no conditions", clusterName, name)
			allStable = false
			continue
		}

		condMap := make(map[string]string)
		for _, c := range conditions {
			cond, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			condType, _ := cond["type"].(string)
			condStatus, _ := cond["status"].(string)
			condMap[condType] = condStatus
		}

		if condMap["Available"] != "True" || condMap["Progressing"] != "False" || condMap["Degraded"] != "False" {
			log.Printf("[%s] ClusterOperator %s not stable: Available=%s Progressing=%s Degraded=%s",
				clusterName, name, condMap["Available"], condMap["Progressing"], condMap["Degraded"])
			allStable = false
		}
	}

	if allStable {
		log.Printf("[%s] All %d ClusterOperators stable", clusterName, len(list.Items))
	}

	return allStable, nil
}

// areCertificatesReady checks if the ingress and api certificates have Ready=True.
func areCertificatesReady(ctx context.Context, spokeDynClient dynamic.Interface, clusterName string) bool {
	certs := []struct {
		namespace string
		name      string
	}{
		{"openshift-ingress", "apps-cert"},
		{"openshift-config", "api-cert"},
	}

	allReady := true
	for _, c := range certs {
		cert, err := spokeDynClient.Resource(certificateGVR).Namespace(c.namespace).Get(ctx, c.name, metav1.GetOptions{})
		if err != nil {
			log.Printf("[%s] Certificate %s/%s not found: %v", clusterName, c.namespace, c.name, err)
			allReady = false
			continue
		}

		ready := false
		if status, ok := cert.Object["status"].(map[string]interface{}); ok {
			if conditions, ok := status["conditions"].([]interface{}); ok {
				for _, cond := range conditions {
					if cm, ok := cond.(map[string]interface{}); ok {
						if cm["type"] == "Ready" && cm["status"] == "True" {
							ready = true
							break
						}
					}
				}
			}
		}

		if !ready {
			log.Printf("[%s] Certificate %s/%s not ready", clusterName, c.namespace, c.name)
			allReady = false
		}
	}

	if allReady {
		log.Printf("[%s] All certificates ready", clusterName)
	}

	return allReady
}

// regenerateKubeconfig generates a new kubeconfig for the given CN via the
// Kubernetes CSR flow on the spoke cluster.
func regenerateKubeconfig(ctx context.Context, spokeClientset kubernetes.Interface, spokeConfig *rest.Config, cn, csrName string, organizations []string) (string, error) {
	// Generate RSA 4096 key pair
	privateKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		return "", fmt.Errorf("generating RSA key: %w", err)
	}

	// Create X.509 CSR
	csrTemplate := &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:   cn,
			Organization: organizations,
		},
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, csrTemplate, privateKey)
	if err != nil {
		return "", fmt.Errorf("creating CSR: %w", err)
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})

	// Delete old CSR if it exists
	_ = spokeClientset.CertificatesV1().CertificateSigningRequests().Delete(ctx, csrName, metav1.DeleteOptions{})

	// Submit CSR to spoke cluster
	var expirationSeconds int32 = 31536000 // one year
	k8sCSR := &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name: csrName,
		},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           csrPEM,
			SignerName:        "kubernetes.io/kube-apiserver-client",
			ExpirationSeconds: &expirationSeconds,
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageClientAuth},
			Groups:            []string{"system:authenticated"},
		},
	}

	createdCSR, err := spokeClientset.CertificatesV1().CertificateSigningRequests().Create(ctx, k8sCSR, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("creating CSR resource: %w", err)
	}
	log.Printf("CSR %s created for CN=%s", csrName, cn)

	// Approve CSR
	createdCSR.Status.Conditions = append(createdCSR.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
		Type:               certificatesv1.CertificateApproved,
		Status:             corev1.ConditionTrue,
		Reason:             "PreludeAuthenticator",
		Message:            "Approved by cluster-authenticator",
		LastUpdateTime:     metav1.Now(),
	})
	_, err = spokeClientset.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, csrName, createdCSR, metav1.UpdateOptions{})
	if err != nil {
		return "", fmt.Errorf("approving CSR: %w", err)
	}
	log.Printf("CSR %s approved", csrName)

	// Wait for signed certificate
	var certPEM []byte
	for i := 0; i < 30; i++ {
		csr, err := spokeClientset.CertificatesV1().CertificateSigningRequests().Get(ctx, csrName, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("getting CSR status: %w", err)
		}
		if len(csr.Status.Certificate) > 0 {
			certPEM = csr.Status.Certificate
			break
		}
		sleepOrDone(ctx, 2*time.Second)
	}
	if certPEM == nil {
		return "", fmt.Errorf("timed out waiting for CSR %s certificate", csrName)
	}
	log.Printf("CSR %s certificate issued", csrName)

	// Extract CA cert from TLS connection to spoke API server
	caCertPEM, err := extractCACert(spokeConfig.Host)
	if err != nil {
		return "", fmt.Errorf("extracting CA cert: %w", err)
	}

	// Encode private key to PEM
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
	})

	// Build kubeconfig YAML
	kubeconfig := buildKubeconfigYAML(spokeConfig.Host, cn, caCertPEM, certPEM, keyPEM)
	return kubeconfig, nil
}

// extractCACert extracts the CA certificate from a TLS connection to the API server.
func extractCACert(host string) ([]byte, error) {
	// Strip scheme if present
	addr := host
	if strings.HasPrefix(addr, "https://") {
		addr = strings.TrimPrefix(addr, "https://")
	} else if strings.HasPrefix(addr, "http://") {
		addr = strings.TrimPrefix(addr, "http://")
	}

	// Ensure port is present
	if !strings.Contains(addr, ":") {
		addr = addr + ":6443"
	}

	conn, err := tls.Dial("tcp", addr, &tls.Config{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return nil, fmt.Errorf("TLS dial to %s: %w", addr, err)
	}
	defer conn.Close()

	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, fmt.Errorf("no certificates from %s", addr)
	}

	// Use the last cert in the chain (root CA) or any CA cert
	var caCert *x509.Certificate
	for i := len(certs) - 1; i >= 0; i-- {
		if certs[i].IsCA {
			caCert = certs[i]
			break
		}
	}
	if caCert == nil {
		// Fall back to last cert in chain
		caCert = certs[len(certs)-1]
	}

	caPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: caCert.Raw,
	})
	return caPEM, nil
}

// buildKubeconfigYAML creates a kubeconfig YAML string with embedded certificates.
func buildKubeconfigYAML(server, user string, caCert, clientCert, clientKey []byte) string {
	caB64 := base64.StdEncoding.EncodeToString(caCert)
	certB64 := base64.StdEncoding.EncodeToString(clientCert)
	keyB64 := base64.StdEncoding.EncodeToString(clientKey)

	// Derive cluster name from server URL
	clusterName := "cluster"
	if strings.Contains(server, "api.") {
		// Extract something like "api.roadshow-xxx.sandbox.opentlc.com" -> use full hostname
		host := strings.TrimPrefix(server, "https://")
		host = strings.TrimPrefix(host, "http://")
		host = strings.Split(host, ":")[0]
		clusterName = host
	}

	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: %s
    server: %s
  name: %s
contexts:
- context:
    cluster: %s
    namespace: default
    user: %s
  name: %s
current-context: %s
preferences: {}
users:
- name: %s
  user:
    client-certificate-data: %s
    client-key-data: %s
`, caB64, server, clusterName, clusterName, user, user, user, user, certB64, keyB64)
}

// createOrUpdateSecret creates or updates a secret with kubeconfig data.
func createOrUpdateSecret(ctx context.Context, hubClientset kubernetes.Interface, namespace, name, kubeconfig string) error {
	secret, err := hubClientset.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Data: map[string][]byte{
				"kubeconfig":     []byte(kubeconfig),
				"raw-kubeconfig": []byte(kubeconfig),
			},
		}
		_, err = hubClientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
		return err
	} else if err != nil {
		return err
	}

	secret.Data["kubeconfig"] = []byte(kubeconfig)
	secret.Data["raw-kubeconfig"] = []byte(kubeconfig)
	_, err = hubClientset.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{})
	return err
}

// createSpokeResources creates the prerequisite resources on the spoke cluster
// for ACM policy deployment.
func createSpokeResources(ctx context.Context, spokeClientset kubernetes.Interface, clusterName string) error {
	// Create configmap prelude in openshift-config (if not exists)
	_, err := spokeClientset.CoreV1().ConfigMaps("openshift-config").Get(ctx, "prelude", metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "prelude",
				Namespace: "openshift-config",
			},
		}
		if _, err := spokeClientset.CoreV1().ConfigMaps("openshift-config").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("creating prelude configmap: %w", err)
		}
		log.Printf("[%s] Created prelude configmap in openshift-config", clusterName)
	} else if err != nil {
		return fmt.Errorf("checking prelude configmap: %w", err)
	} else {
		log.Printf("[%s] Prelude configmap already exists in openshift-config", clusterName)
	}

	return nil
}

// labelClaimAuthenticated sets the prelude-authenticated=true label on a ClusterClaim.
func labelClaimAuthenticated(ctx context.Context, hubDynClient dynamic.Interface, claimName string) error {
	claim, err := hubDynClient.Resource(clusterClaimGVR).Namespace(clusterPoolNamespace).Get(ctx, claimName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting claim: %w", err)
	}
	labels := claim.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels["prelude-auth"] = "done"
	claim.SetLabels(labels)
	_, err = hubDynClient.Resource(clusterClaimGVR).Namespace(clusterPoolNamespace).Update(ctx, claim, metav1.UpdateOptions{})
	return err
}

// claimMatchesPool checks if a ClusterClaim belongs to any of the configured
// ClusterPools.
func claimMatchesPool(obj map[string]interface{}, pools map[string]bool) bool {
	spec, ok := obj["spec"].(map[string]interface{})
	if !ok {
		return false
	}
	name, ok := spec["clusterPoolName"].(string)
	if !ok {
		return false
	}
	return pools[name]
}

// getSpecNamespace returns spec.namespace from a ClusterClaim, or empty if not set.
func getSpecNamespace(obj map[string]interface{}) string {
	spec, ok := obj["spec"].(map[string]interface{})
	if !ok {
		return ""
	}
	ns, ok := spec["namespace"].(string)
	if !ok {
		return ""
	}
	return ns
}

// getAdminKubeconfigSecretName extracts spec.clusterMetadata.adminKubeconfigSecretRef.name
// from a ClusterDeployment object.
func getAdminKubeconfigSecretName(obj map[string]interface{}) string {
	spec, ok := obj["spec"].(map[string]interface{})
	if !ok {
		return ""
	}
	meta, ok := spec["clusterMetadata"].(map[string]interface{})
	if !ok {
		return ""
	}
	ref, ok := meta["adminKubeconfigSecretRef"].(map[string]interface{})
	if !ok {
		return ""
	}
	name, ok := ref["name"].(string)
	if !ok {
		return ""
	}
	return name
}

// extractKubeconfig reads kubeconfig data from a Secret, handling common key names
// and base64-encoded values.
func extractKubeconfig(secret *corev1.Secret) string {
	var data string
	if raw, ok := secret.Data["kubeconfig"]; ok {
		data = string(raw)
	} else if raw, ok := secret.Data["raw-kubeconfig"]; ok {
		data = string(raw)
	} else {
		for _, v := range secret.Data {
			data = string(v)
			break
		}
	}
	if decoded, err := base64.StdEncoding.DecodeString(data); err == nil && len(decoded) > 0 && strings.Contains(string(decoded), "apiVersion") {
		data = string(decoded)
	}
	return data
}

// checkSignerExpiry periodically checks available clusters for CSR signer
// certificate rotation and regenerates kubeconfig certs when needed.
func checkSignerExpiry(ctx context.Context, hubDynClient dynamic.Interface, hubClientset kubernetes.Interface, pools map[string]bool) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()

	// Track clusters whose CSR signer has already rolled (expiry > 25 days).
	// Once confirmed rolled, no need to check again.
	signerRolled := make(map[string]bool)

	// Run immediately on startup, then every 10 minutes
	for {
		log.Printf("Checking CSR signer expiry for available clusters")
		claims, err := hubDynClient.Resource(clusterClaimGVR).Namespace(clusterPoolNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			log.Printf("Warning: error listing ClusterClaims for signer check: %v", err)
		} else {
			for _, claim := range claims.Items {
				if ctx.Err() != nil {
					return
				}

				if !claimMatchesPool(claim.Object, pools) {
					continue
				}

				labels := claim.GetLabels()
				if labels == nil || labels["prelude-auth"] != "done" {
					continue
				}

				// Skip claimed clusters (have a phone label)
				if _, hasPhone := labels["prelude"]; hasPhone {
					continue
				}

				clusterName := getSpecNamespace(claim.Object)
				if clusterName == "" {
					continue
				}

				// Skip clusters whose signer has already rolled
				if signerRolled[clusterName] {
					continue
				}

				claimName := claim.GetName()
				rolled, err := checkAndRenewCerts(ctx, hubDynClient, hubClientset, claimName, clusterName)
				if err != nil {
					log.Printf("Warning: [%s] signer expiry check failed: %v", clusterName, err)
				} else if rolled {
					log.Printf("[%s] CSR signer confirmed rolled, skipping future checks", clusterName)
					signerRolled[clusterName] = true
				}
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// checkAndRenewCerts checks if the CSR signer has rolled on a spoke cluster
// and regenerates kubeconfig client certificates if they have short expiry.
// Returns true if the signer has rolled (expiry > 25 days), false otherwise.
func checkAndRenewCerts(ctx context.Context, hubDynClient dynamic.Interface, hubClientset kubernetes.Interface, claimName, clusterName string) (bool, error) {
	// Get ClusterDeployment and admin kubeconfig secret from hub
	cd, err := hubDynClient.Resource(clusterDeploymentGVR).Namespace(clusterName).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("getting ClusterDeployment: %w", err)
	}

	adminSecretName := getAdminKubeconfigSecretName(cd.Object)
	if adminSecretName == "" {
		return false, fmt.Errorf("could not find adminKubeconfigSecretRef in ClusterDeployment %s", clusterName)
	}

	adminSecret, err := hubClientset.CoreV1().Secrets(clusterName).Get(ctx, adminSecretName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("getting admin kubeconfig secret: %w", err)
	}

	spokeKubeconfigData := extractKubeconfig(adminSecret)
	if spokeKubeconfigData == "" {
		return false, fmt.Errorf("admin kubeconfig secret %s has no kubeconfig data", adminSecretName)
	}

	// Check admin kubeconfig client cert expiry first (cheap, no spoke call needed)
	clientCertPEM, err := extractClientCertFromKubeconfig(spokeKubeconfigData)
	if err != nil {
		return false, fmt.Errorf("extracting client cert from kubeconfig: %w", err)
	}

	clientCertExpiry, err := parseCertExpiry(clientCertPEM)
	if err != nil {
		return false, fmt.Errorf("parsing client cert expiry: %w", err)
	}

	// If client cert expires in more than 1 day, no renewal needed
	if time.Until(clientCertExpiry) > 24*time.Hour {
		return false, nil
	}

	log.Printf("[%s] Client cert expires at %s (within 1 day), checking CSR signer", clusterName, clientCertExpiry.Format(time.RFC3339))

	// Build spoke client to check CSR signer
	spokeConfig, err := clientcmd.RESTConfigFromKubeConfig([]byte(spokeKubeconfigData))
	if err != nil {
		return false, fmt.Errorf("building spoke REST config: %w", err)
	}
	spokeConfig.TLSClientConfig.Insecure = true
	spokeConfig.TLSClientConfig.CAData = nil
	spokeConfig.TLSClientConfig.CAFile = ""

	spokeClientset, err := kubernetes.NewForConfig(spokeConfig)
	if err != nil {
		return false, fmt.Errorf("creating spoke client: %w", err)
	}

	// Check CSR signer expiry on spoke
	signerSecret, err := spokeClientset.CoreV1().Secrets("openshift-kube-controller-manager-operator").Get(ctx, "csr-signer", metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("getting csr-signer secret: %w", err)
	}

	signerCertPEM, ok := signerSecret.Data["tls.crt"]
	if !ok {
		return false, fmt.Errorf("csr-signer secret has no tls.crt data")
	}

	signerExpiry, err := parseCertExpiry(signerCertPEM)
	if err != nil {
		return false, fmt.Errorf("parsing csr-signer cert expiry: %w", err)
	}

	// If signer expires within 25 days (2,160,000 seconds), it hasn't rolled yet
	if time.Until(signerExpiry) <= 25*24*time.Hour {
		log.Printf("[%s] CSR signer expires at %s (within 25 days), signer hasn't rolled yet — skipping", clusterName, signerExpiry.Format(time.RFC3339))
		return false, nil
	}

	// Check CSR signer-signer expiry on spoke
	signerSignerSecret, err := spokeClientset.CoreV1().Secrets("openshift-kube-controller-manager-operator").Get(ctx, "csr-signer-signer", metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("getting csr-signer-signer secret: %w", err)
	}

	signerSignerCertPEM, ok := signerSignerSecret.Data["tls.crt"]
	if !ok {
		return false, fmt.Errorf("csr-signer-signer secret has no tls.crt data")
	}

	signerSignerExpiry, err := parseCertExpiry(signerSignerCertPEM)
	if err != nil {
		return false, fmt.Errorf("parsing csr-signer-signer cert expiry: %w", err)
	}

	if time.Until(signerSignerExpiry) <= 25*24*time.Hour {
		log.Printf("[%s] CSR signer-signer expires at %s (within 25 days), signer-signer hasn't rolled yet — skipping", clusterName, signerSignerExpiry.Format(time.RFC3339))
		return false, nil
	}

	log.Printf("[%s] CSR signer has rolled (expires %s), signer-signer has rolled (expires %s), regenerating kubeconfig certs", clusterName, signerExpiry.Format(time.RFC3339), signerSignerExpiry.Format(time.RFC3339))

	// Regenerate system:admin kubeconfig
	log.Printf("[%s] Regenerating system:admin kubeconfig", clusterName)
	adminKubeconfig, err := regenerateKubeconfig(ctx, spokeClientset, spokeConfig, "system:admin", "auth2kube-systemadmin-access", nil)
	if err != nil {
		return false, fmt.Errorf("regenerating system:admin kubeconfig: %w", err)
	}

	// Verify the issued client cert has a long expiry (> 25 days)
	// The kube-controller-manager may not have loaded the new signer yet,
	// in which case the cert will be short-lived (capped by old signer expiry).
	adminCertExpiry, err := extractKubeconfigClientCertExpiry(adminKubeconfig)
	if err != nil {
		log.Printf("[%s] Warning: could not check issued cert expiry: %v", clusterName, err)
	} else if time.Until(adminCertExpiry) <= 25*24*time.Hour {
		log.Printf("[%s] Issued system:admin cert expires at %s (within 25 days) — kube-controller-manager hasn't loaded new signer yet, will retry", clusterName, adminCertExpiry.Format(time.RFC3339))
		return false, nil
	} else {
		log.Printf("[%s] Issued system:admin cert expires at %s (long-lived, OK)", clusterName, adminCertExpiry.Format(time.RFC3339))
	}

	// Update admin kubeconfig secret on hub
	log.Printf("[%s] Updating admin kubeconfig secret on hub", clusterName)
	adminSecret.Data["kubeconfig"] = []byte(adminKubeconfig)
	adminSecret.Data["raw-kubeconfig"] = []byte(adminKubeconfig)
	if _, err := hubClientset.CoreV1().Secrets(clusterName).Update(ctx, adminSecret, metav1.UpdateOptions{}); err != nil {
		return false, fmt.Errorf("updating admin kubeconfig secret: %w", err)
	}

	// Regenerate admin user kubeconfig
	log.Printf("[%s] Regenerating admin user kubeconfig", clusterName)
	userKubeconfig, err := regenerateKubeconfig(ctx, spokeClientset, spokeConfig, "admin", "auth2kube-admin-access", []string{"admin"})
	if err != nil {
		return false, fmt.Errorf("regenerating admin user kubeconfig: %w", err)
	}

	// Create/update user kubeconfig secret on hub
	userSecretName := strings.Replace(adminSecretName, "-admin-kubeconfig", "-user-kubeconfig", 1)
	log.Printf("[%s] Updating user kubeconfig secret %s on hub", clusterName, userSecretName)
	if err := createOrUpdateSecret(ctx, hubClientset, clusterName, userSecretName, userKubeconfig); err != nil {
		return false, fmt.Errorf("creating/updating user kubeconfig secret: %w", err)
	}

	log.Printf("[%s] Successfully regenerated kubeconfig certs after CSR signer roll", clusterName)
	return true, nil
}

// parseCertExpiry decodes PEM certificate data and returns the NotAfter time.
func parseCertExpiry(pemData []byte) (time.Time, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return time.Time{}, fmt.Errorf("failed to decode PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing certificate: %w", err)
	}
	return cert.NotAfter, nil
}

// extractClientCertFromKubeconfig parses a kubeconfig YAML and returns the
// client-certificate-data PEM bytes from the first user entry.
func extractClientCertFromKubeconfig(kubeconfigData string) ([]byte, error) {
	config, err := clientcmd.Load([]byte(kubeconfigData))
	if err != nil {
		return nil, fmt.Errorf("parsing kubeconfig: %w", err)
	}
	for _, authInfo := range config.AuthInfos {
		if len(authInfo.ClientCertificateData) > 0 {
			return authInfo.ClientCertificateData, nil
		}
	}
	return nil, fmt.Errorf("no client-certificate-data found in kubeconfig")
}

// extractKubeconfigClientCertExpiry parses a kubeconfig string and returns the
// expiry time of the client certificate.
func extractKubeconfigClientCertExpiry(kubeconfigData string) (time.Time, error) {
	certPEM, err := extractClientCertFromKubeconfig(kubeconfigData)
	if err != nil {
		return time.Time{}, err
	}
	return parseCertExpiry(certPEM)
}

// sleepOrDone sleeps for the given duration or returns early if the context is cancelled.
func sleepOrDone(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// applyKeycloakResource creates or updates an unstructured keycloak.org resource
// (KeycloakRealm, KeycloakClient, or KeycloakUser) in the keycloak namespace.
func applyKeycloakResource(ctx context.Context, hubDynClient dynamic.Interface, gvr schema.GroupVersionResource, kind, rendered string) error {
	obj := &unstructured.Unstructured{}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(rendered), 4096)
	if err := decoder.Decode(obj); err != nil {
		return fmt.Errorf("parsing %s template: %w", kind, err)
	}
	name := obj.GetName()

	existing, err := hubDynClient.Resource(gvr).Namespace("keycloak").Get(ctx, name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		obj.SetNamespace("keycloak")
		if _, err := hubDynClient.Resource(gvr).Namespace("keycloak").Create(ctx, obj, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("creating %s: %w", kind, err)
		}
		log.Printf("SSO: Created %s %s", kind, name)
	} else if err != nil {
		return fmt.Errorf("checking %s: %w", kind, err)
	} else {
		obj.SetNamespace("keycloak")
		obj.SetResourceVersion(existing.GetResourceVersion())
		if _, err := hubDynClient.Resource(gvr).Namespace("keycloak").Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("updating %s: %w", kind, err)
		}
		log.Printf("SSO: Updated %s %s", kind, name)
	}
	return nil
}

// createKeycloakRealm creates or updates the KeycloakRealm, KeycloakClient, and
// KeycloakUser CRs on the hub cluster for the given spoke cluster.
func createKeycloakRealm(ctx context.Context, hubDynClient dynamic.Interface, hubClientset kubernetes.Interface, clusterName, keycloakURL, clientSecret, preludePassword string) error {
	// Generate random initial password (overwritten by server at claim time)
	pwBytes := make([]byte, 16)
	if _, err := rand.Read(pwBytes); err != nil {
		return fmt.Errorf("generating initial password: %w", err)
	}
	initialPassword := hex.EncodeToString(pwBytes)

	sub := func(tmpl string) string {
		s := strings.ReplaceAll(tmpl, "$CLUSTER_NAME", clusterName)
		s = strings.ReplaceAll(s, "$CLIENT_SECRET", clientSecret)
		s = strings.ReplaceAll(s, "$PRELUDE_PASSWORD", preludePassword)
		return strings.ReplaceAll(s, "$CHANGEME", initialPassword)
	}

	resources := []struct {
		gvr      schema.GroupVersionResource
		kind     string
		template string
	}{
		{keycloakRealmGVR, "KeycloakRealm", keycloakRealmTemplate},
		{keycloakClientGVR, "KeycloakClient", keycloakClientTemplate},
		{keycloakUserGVR, "KeycloakUser", keycloakPreludeUserTemplate},
		{keycloakUserGVR, "KeycloakUser", keycloakAdminUserTemplate},
	}
	for _, r := range resources {
		if err := applyKeycloakResource(ctx, hubDynClient, r.gvr, r.kind, sub(r.template)); err != nil {
			return err
		}
	}

	// Wait for keycloak pod readiness
	if err := waitForKeycloakPod(ctx, hubClientset); err != nil {
		log.Printf("Warning: SSO: [%s] keycloak pod not ready: %v", clusterName, err)
	}

	return nil
}

// waitForKeycloakPod polls keycloak-0 pod in the keycloak namespace for Ready condition.
func waitForKeycloakPod(ctx context.Context, hubClientset kubernetes.Interface) error {
	for i := 0; i < 12; i++ {
		pod, err := hubClientset.CoreV1().Pods("keycloak").Get(ctx, "keycloak-0", metav1.GetOptions{})
		if err != nil {
			sleepOrDone(ctx, 5*time.Second)
			continue
		}
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
				return nil
			}
		}
		sleepOrDone(ctx, 5*time.Second)
	}
	return fmt.Errorf("keycloak-0 pod not ready after 60s")
}

// patchSpokeOAuthIssuer patches the spoke cluster's OAuth prelude OpenID identity
// provider issuer to point at the cluster's Keycloak realm (kcURL includes the
// rhsso /auth prefix). Idempotent: only updates when the issuer differs.
func patchSpokeOAuthIssuer(ctx context.Context, spokeDynClient dynamic.Interface, clusterName, kcURL string) error {
	issuer := fmt.Sprintf("%s/realms/%s", kcURL, clusterName)
	oauth, err := spokeDynClient.Resource(oauthGVR).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("getting oauth: %w", err)
	}
	idps, found, err := unstructured.NestedSlice(oauth.Object, "spec", "identityProviders")
	if err != nil || !found {
		return fmt.Errorf("oauth has no identityProviders")
	}
	changed := false
	for i, idp := range idps {
		idpMap, ok := idp.(map[string]interface{})
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(idpMap, "name"); name != "prelude" {
			continue
		}
		cur, _, _ := unstructured.NestedString(idpMap, "openID", "issuer")
		if cur == issuer {
			continue
		}
		if err := unstructured.SetNestedField(idpMap, issuer, "openID", "issuer"); err != nil {
			return fmt.Errorf("setting issuer: %w", err)
		}
		idps[i] = idpMap
		changed = true
	}
	if !changed {
		return nil
	}
	if err := unstructured.SetNestedSlice(oauth.Object, idps, "spec", "identityProviders"); err != nil {
		return fmt.Errorf("setting identityProviders: %w", err)
	}
	if _, err := spokeDynClient.Resource(oauthGVR).Update(ctx, oauth, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("updating oauth: %w", err)
	}
	log.Printf("[%s] Patched OAuth prelude issuer to %s", clusterName, issuer)
	return nil
}

// patchSpokeConsoleLogout patches the spoke cluster's console to redirect logout to Keycloak.
func patchSpokeConsoleLogout(ctx context.Context, spokeDynClient dynamic.Interface, clusterName, kcURL string) error {
	logoutURL := fmt.Sprintf("%s/realms/%s/protocol/openid-connect/logout?client_id=ocp-idp", kcURL, clusterName)
	patch := fmt.Sprintf(`{"spec":{"authentication":{"logoutRedirect":"%s"}}}`, logoutURL)
	_, err := spokeDynClient.Resource(consoleGVR).Patch(ctx, "cluster", types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("patching console: %w", err)
	}
	log.Printf("[%s] Patched console logout redirect to %s", clusterName, logoutURL)
	return nil
}

// buildConfig returns a Kubernetes REST config. It uses the KUBECONFIG env var
// or ~/.kube/config if available, otherwise falls back to in-cluster config.
func buildConfig() (*rest.Config, error) {
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			candidate := filepath.Join(home, ".kube", "config")
			if _, err := os.Stat(candidate); err == nil {
				kubeconfig = candidate
			}
		}
	}
	if kubeconfig != "" {
		log.Printf("Using kubeconfig: %s", kubeconfig)
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	log.Printf("Using in-cluster config")
	return rest.InClusterConfig()
}
