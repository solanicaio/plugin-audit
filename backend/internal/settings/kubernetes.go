package settings

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
)

const serviceAccountPath = "/var/run/secrets/kubernetes.io/serviceaccount"

type secret struct {
	APIVersion string            `json:"apiVersion,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	Metadata   metadata          `json:"metadata"`
	Data       map[string]string `json:"data,omitempty"`
	Type       string            `json:"type,omitempty"`
}

type metadata struct {
	Name            string            `json:"name,omitempty"`
	Namespace       string            `json:"namespace,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
}

type secretList struct {
	Items []secret `json:"items"`
}

type configMap struct {
	APIVersion string            `json:"apiVersion,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	Metadata   metadata          `json:"metadata"`
	Data       map[string]string `json:"data,omitempty"`
}

type deployment struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
		Name        string            `json:"name"`
		Namespace   string            `json:"namespace"`
		UID         string            `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Name string `json:"name"`
					Env  []struct {
						Name      string `json:"name"`
						Value     string `json:"value"`
						ValueFrom struct {
							SecretKeyRef struct {
								Name string `json:"name"`
								Key  string `json:"key"`
							} `json:"secretKeyRef"`
						} `json:"valueFrom"`
					} `json:"env"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

type clusterClient interface {
	listSecrets(context.Context, string) ([]secret, error)
	getSecret(context.Context, string, string) (*secret, error)
	upsertSecret(context.Context, string, string, []byte) error
	getConfigMap(context.Context, string, string) (*configMap, error)
	upsertConfigMap(context.Context, string, string, string, map[string]string) error
	getDeployment(context.Context, string, string) (*deployment, error)
	patchDeployment(context.Context, string, string, []byte) error
}

type kubernetesClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newInClusterClient() (*kubernetesClient, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT are required")
	}
	token, err := os.ReadFile(path.Join(serviceAccountPath, "token"))
	if err != nil {
		return nil, fmt.Errorf("read service account token: %w", err)
	}
	ca, err := os.ReadFile(path.Join(serviceAccountPath, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("read service account CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("parse service account CA")
	}
	return &kubernetesClient{
		baseURL: "https://" + netJoinHostPort(host, port),
		token:   strings.TrimSpace(string(token)),
		http: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				RootCAs:    roots,
			}},
		},
	}, nil
}

func netJoinHostPort(host, port string) string {
	if strings.HasPrefix(host, "[") || !strings.Contains(host, ":") {
		return host + ":" + port
	}
	return "[" + host + "]:" + port
}

func (c *kubernetesClient) listSecrets(ctx context.Context, namespace string) ([]secret, error) {
	var list secretList
	err := c.request(ctx, http.MethodGet, "/api/v1/namespaces/"+url.PathEscape(namespace)+"/secrets", nil, "", &list)
	return list.Items, err
}

func (c *kubernetesClient) getSecret(ctx context.Context, namespace, name string) (*secret, error) {
	var result secret
	err := c.request(ctx, http.MethodGet, c.secretPath(namespace, name), nil, "", &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *kubernetesClient) getConfigMap(ctx context.Context, namespace, name string) (*configMap, error) {
	var result configMap
	err := c.request(ctx, http.MethodGet, c.configMapPath(namespace, name), nil, "", &result)
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *kubernetesClient) upsertConfigMap(
	ctx context.Context,
	namespace, name, deploymentName string,
	data map[string]string,
) error {
	stored, err := c.getConfigMap(ctx, namespace, name)
	if err != nil && !isNotFound(err) {
		return err
	}
	dep, err := c.getDeployment(ctx, namespace, deploymentName)
	if err != nil {
		return fmt.Errorf("get ConfigMap owner: %w", err)
	}
	body := struct {
		APIVersion string            `json:"apiVersion,omitempty"`
		Kind       string            `json:"kind,omitempty"`
		Metadata   map[string]any    `json:"metadata"`
		Data       map[string]string `json:"data,omitempty"`
	}{
		APIVersion: "v1",
		Kind:       "ConfigMap",
		Metadata: map[string]any{
			"name":      name,
			"namespace": namespace,
			"ownerReferences": []map[string]any{{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"name":       dep.Metadata.Name,
				"uid":        dep.Metadata.UID,
			}},
		},
		Data: data,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if stored == nil {
		return c.request(ctx, http.MethodPost,
			"/api/v1/namespaces/"+url.PathEscape(namespace)+"/configmaps",
			payload, "application/json", nil)
	}
	patch := map[string]any{
		"data": data,
	}
	payload, err = json.Marshal(patch)
	if err != nil {
		return err
	}
	return c.request(ctx, http.MethodPatch, c.configMapPath(namespace, name), payload,
		"application/merge-patch+json", nil)
}

func (c *kubernetesClient) upsertSecret(ctx context.Context, namespace, name string, value []byte) error {
	stored, err := c.getSecret(ctx, namespace, name)
	if err != nil && !isNotFound(err) {
		return err
	}
	body := secret{
		APIVersion: "v1",
		Kind:       "Secret",
		Metadata: metadata{
			Name:      name,
			Namespace: namespace,
		},
		Data: map[string]string{"uri": base64.StdEncoding.EncodeToString(value)},
		Type: "Opaque",
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if stored == nil {
		return c.request(ctx, http.MethodPost,
			"/api/v1/namespaces/"+url.PathEscape(namespace)+"/secrets", data, "application/json", nil)
	}
	patch := map[string]any{
		"data": map[string]string{
			"uri": base64.StdEncoding.EncodeToString(value),
		},
	}
	data, err = json.Marshal(patch)
	if err != nil {
		return err
	}
	return c.request(ctx, http.MethodPatch, c.secretPath(namespace, name), data,
		"application/merge-patch+json", nil)
}

func (c *kubernetesClient) getDeployment(ctx context.Context, namespace, name string) (*deployment, error) {
	var result deployment
	err := c.request(ctx, http.MethodGet, c.deploymentPath(namespace, name), nil, "", &result)
	return &result, err
}

func (c *kubernetesClient) patchDeployment(ctx context.Context, namespace, name string, patch []byte) error {
	return c.request(ctx, http.MethodPatch, c.deploymentPath(namespace, name), patch,
		"application/strategic-merge-patch+json", nil)
}

func (c *kubernetesClient) secretPath(namespace, name string) string {
	return "/api/v1/namespaces/" + url.PathEscape(namespace) + "/secrets/" + url.PathEscape(name)
}

func (c *kubernetesClient) configMapPath(namespace, name string) string {
	return "/api/v1/namespaces/" + url.PathEscape(namespace) + "/configmaps/" + url.PathEscape(name)
}

func (c *kubernetesClient) deploymentPath(namespace, name string) string {
	return "/apis/apps/v1/namespaces/" + url.PathEscape(namespace) + "/deployments/" + url.PathEscape(name)
}

func (c *kubernetesClient) request(
	ctx context.Context,
	method, endpoint string,
	body []byte,
	contentType string,
	out any,
) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &apiError{status: resp.StatusCode, body: strings.TrimSpace(string(data))}
	}
	if out != nil && len(data) != 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

type apiError struct {
	status int
	body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("Kubernetes API returned %d: %s", e.status, e.body)
}

func isNotFound(err error) bool {
	apiErr, ok := err.(*apiError)
	return ok && apiErr.status == http.StatusNotFound
}
