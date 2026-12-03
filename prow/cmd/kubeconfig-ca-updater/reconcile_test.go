// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// oldCA and newCA are distinct, real PEM-encoded certificates so the production code's
// "contains a certificate" check exercises genuine X.509 parsing.
var (
	oldCA = mustGenerateCACertificate()
	newCA = mustGenerateCACertificate()
)

func mustGenerateCACertificate() []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// inlineKubeconfig builds a kubeconfig with a single cluster that pins its CA inline.
func inlineKubeconfig(ca []byte) []byte {
	config := clientcmdapi.NewConfig()
	config.Clusters["inline"] = &clientcmdapi.Cluster{
		Server:                   "https://inline.example.com",
		CertificateAuthorityData: ca,
	}
	config.AuthInfos["user"] = &clientcmdapi.AuthInfo{Token: "foobar"}
	config.Contexts["inline-ctx"] = &clientcmdapi.Context{Cluster: "inline", AuthInfo: "user"}
	config.CurrentContext = "inline-ctx"
	return writeKubeconfig(config)
}

// fileKubeconfig builds a kubeconfig whose cluster references a CA file instead of inline data.
func fileKubeconfig() []byte {
	config := clientcmdapi.NewConfig()
	config.Clusters["file"] = &clientcmdapi.Cluster{
		Server:               "https://file.example.com",
		CertificateAuthority: "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
	}
	config.AuthInfos["user"] = &clientcmdapi.AuthInfo{Token: "foobar"}
	config.Contexts["file-ctx"] = &clientcmdapi.Context{Cluster: "file", AuthInfo: "user"}
	config.CurrentContext = "file-ctx"
	return writeKubeconfig(config)
}

// twoClusterKubeconfig builds a kubeconfig with two inline-CA clusters reached through different
// servers, so a per-cluster failure can be simulated by server.
func twoClusterKubeconfig() []byte {
	config := clientcmdapi.NewConfig()
	config.Clusters["healthy"] = &clientcmdapi.Cluster{Server: "https://healthy.example.com", CertificateAuthorityData: oldCA}
	config.Clusters["broken"] = &clientcmdapi.Cluster{Server: "https://broken.example.com", CertificateAuthorityData: oldCA}
	config.AuthInfos["user"] = &clientcmdapi.AuthInfo{Token: "foobar"}
	config.Contexts["healthy-ctx"] = &clientcmdapi.Context{Cluster: "healthy", AuthInfo: "user"}
	config.Contexts["broken-ctx"] = &clientcmdapi.Context{Cluster: "broken", AuthInfo: "user"}
	config.CurrentContext = "healthy-ctx"
	return writeKubeconfig(config)
}

func writeKubeconfig(config *clientcmdapi.Config) []byte {
	raw, err := clientcmd.Write(*config)
	Expect(err).NotTo(HaveOccurred())
	return raw
}

// clusterCAData parses a serialized kubeconfig and returns the inline CA of the named cluster.
func clusterCAData(raw []byte, clusterName string) []byte {
	config, err := clientcmd.Load(raw)
	Expect(err).NotTo(HaveOccurred())
	Expect(config.Clusters).To(HaveKey(clusterName))
	return config.Clusters[clusterName].CertificateAuthorityData
}

var _ = Describe("Reconcile", func() {
	var (
		ctx             context.Context
		managedClient   *fake.Clientset
		failVerify      bool
		unreachableHost string
		caConfigMapObj  *corev1.ConfigMap

		newReconciler func() *reconciler
	)

	BeforeEach(func() {
		ctx = context.Background()
		failVerify = false
		unreachableHost = ""
		caConfigMapObj = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kube-public", Name: "kube-root-ca.crt"},
			Data:       map[string]string{"ca.crt": string(newCA)},
		}

		// clientFor returns a fake targeting the CA ConfigMap. A client for unreachableHost, or the
		// verification client (identified by carrying the new CA) when failVerify is set, fails its
		// request.
		clientFor := func(config *rest.Config) (kubernetes.Interface, error) {
			targetClient := fake.NewSimpleClientset(caConfigMapObj)
			failRequest := config.Host == unreachableHost || (failVerify && bytes.Equal(config.CAData, newCA))
			if failRequest {
				targetClient.PrependReactor("get", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("simulated cluster failure")
				})
			}
			return targetClient, nil
		}

		restConfigForContext := func(kubeconfig *clientcmdapi.Config, contextName string) (*rest.Config, error) {
			kubeContext := kubeconfig.Contexts[contextName]
			cluster := kubeconfig.Clusters[kubeContext.Cluster]
			return &rest.Config{
				Host:            cluster.Server,
				TLSClientConfig: rest.TLSClientConfig{CAData: cluster.CertificateAuthorityData},
			}, nil
		}

		newReconciler = func() *reconciler {
			return &reconciler{
				log:                  logrus.NewEntry(logrus.New()),
				client:               managedClient,
				secrets:              []secretReference{{namespace: "prow", name: "kubeconfig"}},
				caConfigMapNamespace: "kube-public",
				caConfigMapName:      "kube-root-ca.crt",
				caConfigMapKey:       "ca.crt",
				restConfigForContext: restConfigForContext,
				clientFor:            clientFor,
			}
		}
	})

	secretWithData := func(data map[string][]byte) {
		managedClient = fake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "prow", Name: "kubeconfig"},
			Data:       data,
		})
	}

	storedSecret := func() *corev1.Secret {
		secret, err := managedClient.CoreV1().Secrets("prow").Get(ctx, "kubeconfig", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return secret
	}

	It("refreshes a stale inline CA", func() {
		secretWithData(map[string][]byte{"kubeconfig": inlineKubeconfig(oldCA)})

		Expect(newReconciler().reconcile(ctx)).To(Succeed())

		Expect(clusterCAData(storedSecret().Data["kubeconfig"], "inline")).To(Equal(newCA))
	})

	It("leaves a cluster that references a CA file untouched", func() {
		original := fileKubeconfig()
		secretWithData(map[string][]byte{"kubeconfig": original})

		Expect(newReconciler().reconcile(ctx)).To(Succeed())

		Expect(storedSecret().Data["kubeconfig"]).To(Equal(original))
	})

	It("does nothing when the inline CA is already up to date", func() {
		original := inlineKubeconfig(newCA)
		secretWithData(map[string][]byte{"kubeconfig": original})

		Expect(newReconciler().reconcile(ctx)).To(Succeed())

		Expect(storedSecret().Data["kubeconfig"]).To(Equal(original))
	})

	It("keeps the existing CA and reports an error when the new CA does not verify", func() {
		failVerify = true
		original := inlineKubeconfig(oldCA)
		secretWithData(map[string][]byte{"kubeconfig": original})

		err := newReconciler().reconcile(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("did not verify"))
		Expect(storedSecret().Data["kubeconfig"]).To(Equal(original))
	})

	It("updates the reachable cluster even when another cluster is unresponsive", func() {
		unreachableHost = "https://broken.example.com"
		secretWithData(map[string][]byte{"kubeconfig": twoClusterKubeconfig()})

		err := newReconciler().reconcile(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("broken"))

		stored := storedSecret().Data["kubeconfig"]
		Expect(clusterCAData(stored, "healthy")).To(Equal(newCA))
		Expect(clusterCAData(stored, "broken")).To(Equal(oldCA))
	})

	It("does not write the secret in dry-run mode", func() {
		original := inlineKubeconfig(oldCA)
		secretWithData(map[string][]byte{"kubeconfig": original})

		r := newReconciler()
		r.dryRun = true
		Expect(r.reconcile(ctx)).To(Succeed())

		Expect(storedSecret().Data["kubeconfig"]).To(Equal(original))
	})

	It("processes multiple data keys and only rewrites the ones that changed", func() {
		stale := inlineKubeconfig(oldCA)
		file := fileKubeconfig()
		secretWithData(map[string][]byte{
			"stale":    stale,
			"file-ca":  file,
			"not-yaml": []byte("this is not a kubeconfig"),
		})

		Expect(newReconciler().reconcile(ctx)).To(Succeed())

		secret := storedSecret()
		Expect(clusterCAData(secret.Data["stale"], "inline")).To(Equal(newCA))
		Expect(secret.Data["file-ca"]).To(Equal(file))
		Expect(secret.Data["not-yaml"]).To(Equal([]byte("this is not a kubeconfig")))
	})

	It("aggregates errors for a missing secret but still processes the others", func() {
		secretWithData(map[string][]byte{"kubeconfig": inlineKubeconfig(oldCA)})

		r := newReconciler()
		r.secrets = []secretReference{
			{namespace: "prow", name: "does-not-exist"},
			{namespace: "prow", name: "kubeconfig"},
		}

		err := r.reconcile(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("does-not-exist"))
		Expect(clusterCAData(storedSecret().Data["kubeconfig"], "inline")).To(Equal(newCA))
	})
})

var _ = Describe("parseSecretReferences", func() {
	It("parses valid namespace/name values", func() {
		references, err := parseSecretReferences([]string{"prow/build", "ci/trusted"})
		Expect(err).NotTo(HaveOccurred())
		Expect(references).To(Equal([]secretReference{
			{namespace: "prow", name: "build"},
			{namespace: "ci", name: "trusted"},
		}))
	})

	It("rejects values that are not namespace/name", func() {
		for _, value := range []string{"build", "prow/", "/build", "a/b/c", ""} {
			_, err := parseSecretReferences([]string{value})
			Expect(err).To(HaveOccurred(), "value %q should be rejected", value)
		}
	})
})
