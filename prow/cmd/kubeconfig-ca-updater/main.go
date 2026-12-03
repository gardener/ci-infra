// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	prowflagutil "sigs.k8s.io/prow/pkg/flagutil"
	"sigs.k8s.io/prow/pkg/interrupts"
	"sigs.k8s.io/prow/pkg/logrusutil"
	"sigs.k8s.io/prow/pkg/pjutil"
)

const controllerName = "kubeconfig-ca-updater"

type options struct {
	kubeconfigSecrets prowflagutil.Strings
	kubeconfig        string

	caConfigMapNamespace string
	caConfigMapName      string
	caConfigMapKey       string

	syncPeriod     time.Duration
	clusterTimeout time.Duration

	dryRun                 bool
	leaderElection         bool
	instrumentationOptions prowflagutil.InstrumentationOptions
	logLevel               string
}

func (o *options) validate() error {
	if len(o.kubeconfigSecrets.Strings()) == 0 {
		return fmt.Errorf("please provide at least one --kubeconfig-secret")
	}
	if _, err := parseSecretReferences(o.kubeconfigSecrets.Strings()); err != nil {
		return err
	}
	if o.caConfigMapNamespace == "" || o.caConfigMapName == "" || o.caConfigMapKey == "" {
		return fmt.Errorf("--ca-configmap-namespace, --ca-configmap-name and --ca-configmap-key must not be empty")
	}
	if o.syncPeriod > 0 && o.clusterTimeout >= o.syncPeriod {
		return fmt.Errorf("--cluster-timeout (%s) must be smaller than --sync-period (%s)", o.clusterTimeout, o.syncPeriod)
	}
	return nil
}

func gatherOptions() options {
	o := options{}
	fs := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	fs.Var(&o.kubeconfigSecrets, "kubeconfig-secret", "Namespace/name of a kubeconfig secret to reconcile. Can be passed multiple times.")
	fs.StringVar(&o.kubeconfig, "kubeconfig", "", "Path to a kubeconfig for the management cluster. Defaults to the in-cluster config, or $KUBECONFIG / ~/.kube/config when set.")
	fs.StringVar(&o.caConfigMapNamespace, "ca-configmap-namespace", "kube-public", "Namespace of the ConfigMap holding the cluster CA on the target clusters. Prefer a namespace that needs no additional permissions, e.g. kube-public.")
	fs.StringVar(&o.caConfigMapName, "ca-configmap-name", "kube-root-ca.crt", "Name of the ConfigMap holding the cluster CA on the target clusters.")
	fs.StringVar(&o.caConfigMapKey, "ca-configmap-key", "ca.crt", "Key in the CA ConfigMap holding the PEM-encoded CA certificate.")
	fs.DurationVar(&o.syncPeriod, "sync-period", 5*time.Minute, "Period between reconciliations. Set to 0 to reconcile once and exit.")
	fs.DurationVar(&o.clusterTimeout, "cluster-timeout", time.Minute, "Timeout for the calls to a single target cluster, so an unresponsive one does not delay the others.")
	fs.BoolVar(&o.dryRun, "dry-run", true, "Dry run for testing. Reads the secrets but does not mutate them.")
	fs.BoolVar(&o.leaderElection, "leader-election", true, "Run leader election so only one replica reconciles at a time. Independent of --dry-run.")
	fs.StringVar(&o.logLevel, "log-level", "info", fmt.Sprintf("Log level is one of %v.", logrus.AllLevels))
	o.instrumentationOptions.AddFlags(fs)
	if err := fs.Parse(os.Args[1:]); err != nil {
		logrus.WithError(err).Fatal("Unable to parse command line flags")
	}
	return o
}

func main() {
	logrusutil.Init(&logrusutil.DefaultFieldsFormatter{
		PrintLineNumber:  true,
		WrappedFormatter: logrus.StandardLogger().Formatter,
	})

	o := gatherOptions()
	if err := o.validate(); err != nil {
		logrus.WithError(err).Fatal("Invalid options")
	}

	logLevel, err := logrus.ParseLevel(o.logLevel)
	if err != nil {
		logrus.WithError(err).Fatal("Failed to parse loglevel")
	}
	logrus.SetLevel(logLevel)
	log := logrus.StandardLogger().WithField("controller", controllerName)

	secrets, err := parseSecretReferences(o.kubeconfigSecrets.Strings())
	if err != nil {
		log.WithError(err).Fatal("Invalid --kubeconfig-secret")
	}

	restConfig, err := getRestConfig(o.kubeconfig)
	if err != nil {
		log.WithError(err).Fatal("Error getting rest config.")
	}
	client, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		log.WithError(err).Fatal("Error creating Kubernetes client.")
	}

	r := &reconciler{
		log:                  log,
		client:               client,
		secrets:              secrets,
		dryRun:               o.dryRun,
		caConfigMapNamespace: o.caConfigMapNamespace,
		caConfigMapName:      o.caConfigMapName,
		caConfigMapKey:       o.caConfigMapKey,
		clusterTimeout:       o.clusterTimeout,
		restConfigForContext: defaultRESTConfigForContext,
		clientFor:            defaultClientFor,
	}

	if o.syncPeriod <= 0 {
		log.Info("Running one-shot reconciliation (sync-period <= 0).")
		if err := r.reconcile(context.Background()); err != nil {
			log.WithError(err).Fatal("Reconciliation finished with errors.")
		}
		log.Info("One-shot reconciliation complete.")
		return
	}

	health := pjutil.NewHealthOnPort(o.instrumentationOptions.HealthPort)
	health.ServeReady()

	defer interrupts.WaitForGracefulShutdown()

	if o.leaderElection {
		identity := leaderElectionIdentity()
		log.WithField("identity", identity).Info("Running periodic reconciliation with leader election.")
		interrupts.Run(func(ctx context.Context) {
			r.reconcileWithLeaderElection(ctx, leaderElectionNamespace(), identity, o.syncPeriod)
		})
	} else {
		log.Info("Leader election disabled: running periodic reconciliation directly.")
		interrupts.Run(func(ctx context.Context) {
			r.runReconcileLoop(ctx, o.syncPeriod)
		})
	}
}

// getRestConfig builds the REST config for the management cluster. It prefers the explicit
// --kubeconfig path, then the KUBECONFIG env var or ~/.kube/config, and otherwise the in-cluster
// config (the usual case when running as a pod).
func getRestConfig(kubeconfig string) (*rest.Config, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		loadingRules.ExplicitPath = kubeconfig
	}
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
}

// parseSecretReferences parses namespace/name values as passed via --kubeconfig-secret.
func parseSecretReferences(values []string) ([]secretReference, error) {
	references := make([]secretReference, 0, len(values))
	for _, value := range values {
		parts := strings.Split(value, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("invalid secret reference %q, expected format namespace/name", value)
		}
		references = append(references, secretReference{namespace: parts[0], name: parts[1]})
	}
	return references, nil
}

// leaderElectionIdentity returns this replica's identity, the pod name (downward API) or hostname.
func leaderElectionIdentity() string {
	if name := os.Getenv("POD_NAME"); name != "" {
		return name
	}
	hostname, err := os.Hostname()
	if err != nil {
		logrus.WithError(err).Fatal("Error getting hostname for leader election identity.")
	}
	return hostname
}

// leaderElectionNamespace returns the lease namespace from the downward API.
func leaderElectionNamespace() string {
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		logrus.Fatal("POD_NAMESPACE environment variable must be set for leader election.")
	}
	return namespace
}
