// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"github.com/sirupsen/logrus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// secretReference identifies a kubeconfig secret to reconcile.
type secretReference struct {
	namespace string
	name      string
}

func (s secretReference) String() string {
	return s.namespace + "/" + s.name
}

// reconciler refreshes the inline certificate-authority-data of configured kubeconfig secrets.
type reconciler struct {
	log     *logrus.Entry
	client  kubernetes.Interface
	secrets []secretReference
	dryRun  bool

	caConfigMapNamespace string
	caConfigMapName      string
	caConfigMapKey       string

	// clusterTimeout bounds the calls to a single target cluster, so an unresponsive one does not
	// delay the others. Zero disables it.
	clusterTimeout time.Duration

	// restConfigForContext and clientFor are fields so tests can stub client construction.
	restConfigForContext func(apiConfig *clientcmdapi.Config, contextName string) (*rest.Config, error)
	clientFor            func(*rest.Config) (kubernetes.Interface, error)
}

func defaultRESTConfigForContext(apiConfig *clientcmdapi.Config, contextName string) (*rest.Config, error) {
	return clientcmd.NewNonInteractiveClientConfig(*apiConfig, contextName, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
}

func defaultClientFor(config *rest.Config) (kubernetes.Interface, error) {
	return kubernetes.NewForConfig(config)
}

// reconcile reconciles all configured secrets, continuing past a failing one.
func (r *reconciler) reconcile(ctx context.Context) error {
	var errs []error
	for _, reference := range r.secrets {
		if err := r.reconcileSecret(ctx, reference); err != nil {
			errs = append(errs, fmt.Errorf("secret %s: %w", reference, err))
		}
	}
	return utilerrors.NewAggregate(errs)
}

// runReconcileLoop reconciles immediately and then once per period until ctx is cancelled.
func (r *reconciler) runReconcileLoop(ctx context.Context, period time.Duration) {
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		start := time.Now()
		reconcileCtx, cancel := context.WithTimeout(ctx, period)
		err := r.reconcile(reconcileCtx)
		if err != nil {
			r.log.WithError(err).Error("Error during periodic reconciliation.")
		}
		r.log.WithField("duration", time.Since(start).String()).Info("Reconciliation complete.")
		cancel()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// reconcileSecret refreshes the CA data of every kubeconfig stored in the given secret.
func (r *reconciler) reconcileSecret(ctx context.Context, reference secretReference) error {
	log := r.log.WithField("secret", reference.String())

	secret, err := r.client.CoreV1().Secrets(reference.namespace).Get(ctx, reference.name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get secret: %w", err)
	}

	updated := secret.DeepCopy()
	changed := false
	var errs []error

	// Sort for deterministic processing.
	keys := make([]string, 0, len(secret.Data))
	for key := range secret.Data {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		keyLog := log.WithField("key", key)
		kubeconfig, err := clientcmd.Load(secret.Data[key])
		if err != nil {
			keyLog.WithError(err).Debug("Data key is not a valid kubeconfig, skipping.")
			continue
		}
		if len(kubeconfig.Clusters) == 0 {
			continue
		}

		keyChanged, err := r.updateKubeconfig(ctx, keyLog, kubeconfig)
		if err != nil {
			errs = append(errs, fmt.Errorf("key %q: %w", key, err))
		}
		if !keyChanged {
			continue
		}

		serialized, err := clientcmd.Write(*kubeconfig)
		if err != nil {
			errs = append(errs, fmt.Errorf("key %q: failed to serialize updated kubeconfig: %w", key, err))
			continue
		}
		updated.Data[key] = serialized
		changed = true
	}

	if changed {
		if r.dryRun {
			log.Info("Dry-run: would update kubeconfig secret with refreshed certificate authority data.")
		} else {
			_, err := r.client.CoreV1().Secrets(reference.namespace).Update(ctx, updated, metav1.UpdateOptions{})
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to update secret: %w", err))
			} else {
				log.Info("Updated kubeconfig secret with refreshed certificate authority data.")
			}
		}
	}

	return utilerrors.NewAggregate(errs)
}

// updateKubeconfig refreshes the inline CA of each cluster that has one. It iterates contexts
// because a cluster is only reachable through a context's credentials. Reports whether it changed.
func (r *reconciler) updateKubeconfig(ctx context.Context, log *logrus.Entry, kubeconfig *clientcmdapi.Config) (bool, error) {
	changed := false
	var errs []error

	// Sort so a cluster referenced by several contexts is always handled through the same one.
	contextNames := make([]string, 0, len(kubeconfig.Contexts))
	for name := range kubeconfig.Contexts {
		contextNames = append(contextNames, name)
	}
	sort.Strings(contextNames)

	handled := map[string]bool{}
	for _, contextName := range contextNames {
		kubeContext := kubeconfig.Contexts[contextName]
		if kubeContext == nil {
			continue
		}
		clusterName := kubeContext.Cluster
		cluster := kubeconfig.Clusters[clusterName]
		if cluster == nil || handled[clusterName] {
			continue
		}
		handled[clusterName] = true

		clusterLog := log.WithField("cluster", clusterName)

		// Skip entries without an inline certificate.
		if len(cluster.CertificateAuthorityData) == 0 {
			clusterLog.Debug("Cluster certificate-authority-data does not contain a certificate, skipping.")
			continue
		}

		clusterChanged, err := r.refreshClusterCA(ctx, kubeconfig, contextName, cluster, clusterLog)
		if err != nil {
			errs = append(errs, fmt.Errorf("cluster %q: %w", clusterName, err))
			continue
		}
		changed = changed || clusterChanged
	}

	return changed, utilerrors.NewAggregate(errs)
}

// refreshClusterCA fetches the cluster CA, verifies it connects, and updates the cluster in place.
// Its own timeout keeps a single unresponsive cluster from delaying the others.
func (r *reconciler) refreshClusterCA(ctx context.Context, kubeconfig *clientcmdapi.Config, contextName string, cluster *clientcmdapi.Cluster, log *logrus.Entry) (bool, error) {
	if r.clusterTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.clusterTimeout)
		defer cancel()
	}

	newCA, restConfig, err := r.fetchClusterCA(ctx, kubeconfig, contextName)
	if err != nil {
		return false, err
	}

	if bytes.Equal(bytes.TrimSpace(newCA), bytes.TrimSpace(cluster.CertificateAuthorityData)) {
		log.Debug("Certificate authority data is already up to date.")
		return false, nil
	}

	// Verify the fetched CA connects before persisting: the controller authenticates with this
	// very kubeconfig, so a bad CA would lock it out.
	if err := r.verifyCA(ctx, restConfig, newCA); err != nil {
		return false, fmt.Errorf("new certificate authority did not verify, keeping existing one: %w", err)
	}

	log.WithFields(logrus.Fields{
		"oldCA": fingerprint(cluster.CertificateAuthorityData),
		"newCA": fingerprint(newCA),
	}).Info("Refreshing certificate-authority-data.")
	cluster.CertificateAuthorityData = newCA

	return true, nil
}

// fetchClusterCA reads the cluster CA through the given context and returns it with the REST
// config, which verifyCA reuses.
func (r *reconciler) fetchClusterCA(ctx context.Context, apiConfig *clientcmdapi.Config, contextName string) ([]byte, *rest.Config, error) {
	restConfig, err := r.restConfigForContext(apiConfig, contextName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build client config for context %q: %w", contextName, err)
	}
	client, err := r.clientFor(restConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build client for context %q: %w", contextName, err)
	}
	ca, err := r.readCA(ctx, client)
	if err != nil {
		return nil, nil, err
	}
	return ca, restConfig, nil
}

func (r *reconciler) readCA(ctx context.Context, client kubernetes.Interface) ([]byte, error) {
	configMap, err := client.CoreV1().ConfigMaps(r.caConfigMapNamespace).Get(ctx, r.caConfigMapName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get ConfigMap %s/%s: %w", r.caConfigMapNamespace, r.caConfigMapName, err)
	}
	ca, ok := configMap.Data[r.caConfigMapKey]
	if !ok || ca == "" {
		return nil, fmt.Errorf("ConfigMap %s/%s has no non-empty key %q", r.caConfigMapNamespace, r.caConfigMapName, r.caConfigMapKey)
	}
	return []byte(ca), nil
}

// verifyCA confirms the server is trusted by newCA, using the existing credentials.
func (r *reconciler) verifyCA(ctx context.Context, base *rest.Config, newCA []byte) error {
	verifyConfig := rest.CopyConfig(base)
	verifyConfig.CAData = newCA
	verifyConfig.CAFile = ""

	client, err := r.clientFor(verifyConfig)
	if err != nil {
		return fmt.Errorf("failed to build verification client: %w", err)
	}
	if _, err := client.CoreV1().ConfigMaps(r.caConfigMapNamespace).Get(ctx, r.caConfigMapName, metav1.GetOptions{}); err != nil {
		return fmt.Errorf("verification request with new CA failed: %w", err)
	}
	return nil
}

// fingerprint returns a short, log-friendly identifier of a CA certificate.
func fingerprint(data []byte) string {
	sum := sha256.Sum256(bytes.TrimSpace(data))
	return hex.EncodeToString(sum[:])[:16]
}
