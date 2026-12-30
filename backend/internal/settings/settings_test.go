package settings

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/openeverest/plugin-audit/backend/internal/config"
	"github.com/openeverest/plugin-audit/backend/internal/core"
)

type fakeCluster struct {
	deployment *deployment
	secrets    []secret
	uri        string
	patch      []byte
	secretName string
	configMap  map[string]string
}

func (f *fakeCluster) listSecrets(context.Context, string) ([]secret, error) {
	return f.secrets, nil
}

func (f *fakeCluster) getSecret(_ context.Context, _, name string) (*secret, error) {
	for i := range f.secrets {
		if f.secrets[i].Metadata.Name == name {
			return &f.secrets[i], nil
		}
	}
	return nil, &apiError{status: http.StatusNotFound}
}

func (f *fakeCluster) upsertSecret(_ context.Context, _, name string, value []byte) error {
	f.secretName = name
	f.uri = string(value)
	return nil
}

func (f *fakeCluster) getConfigMap(context.Context, string, string) (*configMap, error) {
	if f.configMap == nil {
		return nil, &apiError{status: http.StatusNotFound}
	}
	return &configMap{Data: f.configMap}, nil
}

func (f *fakeCluster) upsertConfigMap(
	_ context.Context,
	_, _, _ string,
	data map[string]string,
) error {
	f.configMap = data
	return nil
}

func (f *fakeCluster) getDeployment(context.Context, string, string) (*deployment, error) {
	if f.deployment == nil {
		return &deployment{}, nil
	}
	return f.deployment, nil
}

func (f *fakeCluster) patchDeployment(_ context.Context, _, _ string, patch []byte) error {
	f.patch = patch
	return nil
}

func newTestService(t *testing.T, cluster clusterClient) (*Service, *httptest.Server) {
	t.Helper()
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/permissions":
			_, _ = w.Write([]byte(`{"enabled":false}`))
		case "/v1/self-access-reviews":
			_, _ = w.Write([]byte(`{"items":[{"id":"configure","decision":"allowed"}]}`))
		case "/v1/clusters/main/namespaces":
			_, _ = w.Write([]byte(`["databases"]`))
		case "/v1/clusters/main/namespaces/databases/instances":
			_, _ = w.Write([]byte(`{"items":[
				{"metadata":{"name":"audit-db"},"spec":{"providerRef":{"name":"provider-percona-postgresql"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
				{"metadata":{"name":"other-db"},"spec":{"providerRef":{"name":"provider-percona-mongodb"}}}
			]}`))
		case "/v1/clusters/main/namespaces/databases/instances/audit-db/connection":
			_, _ = w.Write([]byte(`{"uri":"postgres://instance-user:password@db:5432/audit","provider":"provider-percona-postgresql","type":"postgresql"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	return &Service{
		cfg: config.Config{
			Core:              core.Location{URL: host.URL, URLFrom: core.URLEnv},
			Cluster:           "main",
			RuntimeNamespace:  "openeverest-system",
			RuntimeDeployment: "audit",
			RuntimeContainer:  "audit",
			RuntimeSecret:     "audit-postgres",
			RuntimeConfigMap:  "audit-storage",
		},
		cluster:     cluster,
		http:        host.Client(),
		validateURI: func(context.Context, string) error { return nil },
		now:         func() time.Time { return time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC) },
	}, host
}

func TestGetStorageSettings(t *testing.T) {
	dep := &deployment{}
	dep.Metadata.Annotations = map[string]string{}
	dep.Spec.Template.Spec.Containers = append(dep.Spec.Template.Spec.Containers, struct {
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
	}{Name: "audit"})
	dep.Spec.Template.Spec.Containers[0].Env = append(dep.Spec.Template.Spec.Containers[0].Env, struct {
		Name      string `json:"name"`
		Value     string `json:"value"`
		ValueFrom struct {
			SecretKeyRef struct {
				Name string `json:"name"`
				Key  string `json:"key"`
			} `json:"secretKeyRef"`
		} `json:"valueFrom"`
	}{Name: "AUDIT_DB_DRIVER", Value: "postgres"})
	dep.Spec.Template.Spec.Containers[0].Env = append(dep.Spec.Template.Spec.Containers[0].Env, struct {
		Name      string `json:"name"`
		Value     string `json:"value"`
		ValueFrom struct {
			SecretKeyRef struct {
				Name string `json:"name"`
				Key  string `json:"key"`
			} `json:"secretKeyRef"`
		} `json:"valueFrom"`
	}{Name: "AUDIT_DB_URI"})
	dep.Spec.Template.Spec.Containers[0].Env[1].ValueFrom.SecretKeyRef.Name = "external-postgres"
	cluster := &fakeCluster{
		deployment: dep,
		secrets: []secret{
			{Metadata: metadata{Name: "external-postgres"}, Data: map[string]string{"uri": "hidden"}},
			{Metadata: metadata{Name: "unrelated"}},
		},
	}
	service, host := newTestService(t, cluster)
	t.Cleanup(host.Close)

	state, err := service.Get(t.Context(), "delegated")
	if err != nil {
		t.Fatal(err)
	}
	if state.Driver != "postgres" || state.Source != "secret" || state.SecretName != "external-postgres" {
		t.Fatalf("unexpected current storage: %+v", state)
	}
	if !slices.Equal(state.Secrets, []string{"external-postgres"}) {
		t.Fatalf("unexpected Secrets: %v", state.Secrets)
	}
	if len(state.Instances) != 1 || state.Instances[0].Name != "audit-db" || !state.Instances[0].Ready {
		t.Fatalf("unexpected instances: %+v", state.Instances)
	}
}

func TestSaveStorageFromEachCredentialSource(t *testing.T) {
	tests := []struct {
		name         string
		request      SaveRequest
		secrets      []secret
		wantURI      string
		wantSecret   string
		wantInstance string
	}{
		{
			name:       "URI",
			request:    SaveRequest{Driver: "postgres", Source: "uri", URI: "postgres://uri-user:password@db:5432/audit"},
			wantURI:    "postgres://uri-user:password@db:5432/audit",
			wantSecret: "audit-postgres",
		},
		{
			name:    "existing Secret",
			request: SaveRequest{Driver: "postgres", Source: "secret", SecretName: "external-postgres"},
			secrets: []secret{{
				Metadata: metadata{Name: "external-postgres"},
				Data: map[string]string{
					"uri": base64.StdEncoding.EncodeToString([]byte("postgres://secret-user:password@db:5432/audit")),
				},
			}},
			wantURI:    "postgres://secret-user:password@db:5432/audit",
			wantSecret: "external-postgres",
		},
		{
			name: "OpenEverest Instance",
			request: SaveRequest{
				Driver: "postgres", Source: "instance",
				InstanceNamespace: "databases", InstanceName: "audit-db",
			},
			wantURI:      "postgres://instance-user:password@db:5432/audit",
			wantSecret:   "audit-postgres",
			wantInstance: "databases/audit-db",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cluster := &fakeCluster{secrets: test.secrets}
			service, host := newTestService(t, cluster)
			t.Cleanup(host.Close)
			var validated string
			service.validateURI = func(_ context.Context, uri string) error {
				validated = uri
				return nil
			}
			if err := service.Save(t.Context(), "delegated", test.request); err != nil {
				t.Fatal(err)
			}
			if validated != test.wantURI {
				t.Fatalf("validated %q, want %q", validated, test.wantURI)
			}
			var patch deploymentPatch
			if err := json.Unmarshal(cluster.patch, &patch); err != nil {
				t.Fatal(err)
			}
			if cluster.configMap[configSecretName] != test.wantSecret {
				t.Fatalf("saved Secret %q, want %q", cluster.configMap[configSecretName], test.wantSecret)
			}
			if cluster.configMap[configInstance] != test.wantInstance {
				t.Fatalf("saved instance %q, want %q", cluster.configMap[configInstance], test.wantInstance)
			}
			if patch.Spec.Template.Metadata.Annotations[revisionAnnotation] == "" {
				t.Fatal("pod template is missing rollout revision")
			}

			if test.wantSecret == "audit-postgres" && cluster.uri != test.wantURI {
				t.Fatalf("stored URI %q, want %q", cluster.uri, test.wantURI)
			}
		})
	}
}

func TestResolveStorageUsesDurableConfiguration(t *testing.T) {
	uri := "postgres://audit:password@db:5432/audit"
	cluster := &fakeCluster{
		configMap: map[string]string{
			configDriver:     "postgres",
			configSource:     "secret",
			configSecretName: "durable-postgres",
		},
		secrets: []secret{{
			Metadata: metadata{Name: "durable-postgres"},
			Data: map[string]string{
				"uri": base64.StdEncoding.EncodeToString([]byte(uri)),
			},
		}},
	}
	service, host := newTestService(t, cluster)
	t.Cleanup(host.Close)

	resolved, err := service.Resolve(t.Context(), config.Config{
		DBDriver: "sqlite",
		DBPath:   "/data/audit.db",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.DBDriver != "postgres" || resolved.DBURI != uri {
		t.Fatalf("durable configuration was not applied: %+v", resolved)
	}
}

func TestResolveStorageMaterializesHelmDefaults(t *testing.T) {
	cluster := &fakeCluster{}
	service, host := newTestService(t, cluster)
	t.Cleanup(host.Close)
	initial := config.Config{DBDriver: "sqlite", DBPath: "/data/audit.db"}

	resolved, err := service.Resolve(t.Context(), initial)
	if err != nil {
		t.Fatal(err)
	}

	if resolved != initial {
		t.Fatalf("Helm defaults changed: got %+v, want %+v", resolved, initial)
	}
	if cluster.configMap[configDriver] != "sqlite" {
		t.Fatalf("Helm defaults were not persisted: %v", cluster.configMap)
	}
}

func TestDurableConfigurationWinsOverHelmDeploymentValues(t *testing.T) {
	uri := "postgres://audit:password@db:5432/audit"
	cluster := &fakeCluster{
		deployment: &deployment{},
		configMap: map[string]string{
			configDriver:     "postgres",
			configSource:     "secret",
			configSecretName: "durable-postgres",
		},
		secrets: []secret{{
			Metadata: metadata{Name: "durable-postgres"},
			Data: map[string]string{
				"uri": base64.StdEncoding.EncodeToString([]byte(uri)),
			},
		}},
	}
	service, host := newTestService(t, cluster)
	t.Cleanup(host.Close)

	state, err := service.currentState(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state.Driver != "postgres" || state.SecretName != "durable-postgres" {
		t.Fatalf("deployment state took precedence over durable configuration: %+v", state)
	}
	resolved, err := service.Resolve(t.Context(), config.Config{
		DBDriver: "sqlite",
		DBPath:   "/data/audit.db",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.DBURI != uri {
		t.Fatalf("durable URI not resolved: %q", resolved.DBURI)
	}
}

func TestResolveStorageFailsClosedWhenDurableSecretIsMissing(t *testing.T) {
	cluster := &fakeCluster{
		configMap: map[string]string{
			configDriver:     "postgres",
			configSecretName: "missing",
		},
	}
	service, host := newTestService(t, cluster)
	t.Cleanup(host.Close)

	resolved, err := service.Resolve(t.Context(), config.Config{
		DBDriver: "sqlite",
		DBPath:   "/data/audit.db",
	})
	if err == nil {
		t.Fatal("missing durable Secret silently fell back to Helm defaults")
	}
	if resolved.DBDriver != "postgres" || resolved.DBURI != "" {
		t.Fatalf("failed durable configuration did not fail closed: %+v", resolved)
	}
}

func TestSaveStorageRequiresDelegatedUser(t *testing.T) {
	cluster := &fakeCluster{}
	service, host := newTestService(t, cluster)
	t.Cleanup(host.Close)

	err := service.Save(t.Context(), "", SaveRequest{Driver: "sqlite"})
	if err != errUnauthorized {
		t.Fatalf("Save error = %v, want unauthorized", err)
	}
	if cluster.patch != nil {
		t.Fatal("deployment changed without a delegated user")
	}
}

func TestSaveStorageAllowsLegacyServiceTokenOnlyWithRBACDisabled(t *testing.T) {
	cluster := &fakeCluster{}
	service, host := newTestService(t, cluster)
	t.Cleanup(host.Close)
	service.serviceToken = func(context.Context) (string, error) {
		return "service-token", nil
	}

	if err := service.Save(t.Context(), "", SaveRequest{Driver: "sqlite"}); err != nil {
		t.Fatal(err)
	}
	if cluster.patch == nil {
		t.Fatal("deployment was not patched")
	}
}
