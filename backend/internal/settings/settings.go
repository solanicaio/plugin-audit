package settings

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/openeverest/plugin-audit/backend/internal/config"
	"github.com/openeverest/plugin-audit/backend/internal/store"
)

const (
	sourceAnnotation   = "audit.openeverest.io/storage-source"
	secretAnnotation   = "audit.openeverest.io/storage-secret"
	instanceAnnotation = "audit.openeverest.io/storage-instance"
	revisionAnnotation = "audit.openeverest.io/storage-revision"
)

const (
	configDriver     = "driver"
	configSource     = "source"
	configSecretName = "secretName"
	configInstance   = "instance"
)

type State struct {
	Driver       string           `json:"driver"`
	Source       string           `json:"source,omitempty"`
	SecretName   string           `json:"secretName,omitempty"`
	Instance     *InstanceOption  `json:"instance,omitempty"`
	Secrets      []string         `json:"secrets"`
	Instances    []InstanceOption `json:"instances"`
	CanConfigure bool             `json:"canConfigure"`
}

type InstanceOption struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Provider  string `json:"provider,omitempty"`
	Ready     bool   `json:"ready"`
}

type SaveRequest struct {
	Driver            string `json:"driver"`
	Source            string `json:"source"`
	URI               string `json:"uri"`
	SecretName        string `json:"secretName"`
	InstanceNamespace string `json:"instanceNamespace"`
	InstanceName      string `json:"instanceName"`
}

type Service struct {
	cfg          config.Config
	cluster      clusterClient
	http         *http.Client
	validateURI  func(context.Context, string) error
	serviceToken func(context.Context) (string, error)
	now          func() time.Time
}

func NewInCluster(
	cfg config.Config,
	serviceToken func(context.Context) (string, error),
) (*Service, error) {
	if cfg.RuntimeNamespace == "" || cfg.RuntimeDeployment == "" {
		return nil, errors.New("runtime namespace and deployment are required")
	}
	client, err := newInClusterClient()
	if err != nil {
		return nil, err
	}
	return &Service{
		cfg:          cfg,
		cluster:      client,
		http:         &http.Client{Timeout: 30 * time.Second},
		validateURI:  store.ValidatePostgres,
		serviceToken: serviceToken,
		now:          time.Now,
	}, nil
}

func (s *Service) SetServiceToken(serviceToken func(context.Context) (string, error)) {
	s.serviceToken = serviceToken
}

func (s *Service) Get(ctx context.Context, delegatedToken string) (*State, error) {
	token, legacy, err := s.authorizedToken(ctx, delegatedToken)
	if err != nil {
		return nil, err
	}
	state, err := s.currentState(ctx)
	if err != nil {
		return nil, err
	}
	state.Secrets = []string{}
	state.Instances = []InstanceOption{}
	if legacy {
		state.CanConfigure = true
	} else {
		state.CanConfigure, err = s.reviewOperation(ctx, token, accessItem{
			ID:        "configure",
			Operation: "patchSecret",
			Params: map[string]string{
				"cluster": s.cfg.Cluster, "namespace": s.cfg.RuntimeNamespace,
				"name": s.cfg.RuntimeSecret,
			},
		})
		if err != nil {
			return nil, err
		}
	}
	if state.CanConfigure {
		canListSecrets := legacy
		if !legacy {
			canListSecrets, err = s.reviewOperation(ctx, token, accessItem{
				ID:        "list-secrets",
				Operation: "listSecrets",
				Params: map[string]string{
					"cluster": s.cfg.Cluster, "namespace": s.cfg.RuntimeNamespace,
				},
			})
			if err != nil {
				return nil, err
			}
		}
		if canListSecrets {
			secrets, listErr := s.cluster.listSecrets(ctx, s.cfg.RuntimeNamespace)
			if listErr != nil {
				return nil, fmt.Errorf("list audit Secrets: %w", listErr)
			}
			for _, item := range secrets {
				if _, ok := item.Data["uri"]; ok {
					state.Secrets = append(state.Secrets, item.Metadata.Name)
				}
			}
			slices.Sort(state.Secrets)
		}
		state.Instances, err = s.listPostgresInstances(ctx, token)
		if err != nil && !errors.Is(err, errForbidden) {
			return nil, err
		}
	}
	return state, nil
}

func (s *Service) currentState(ctx context.Context) (*State, error) {
	stored, err := s.cluster.getConfigMap(ctx, s.cfg.RuntimeNamespace, s.cfg.RuntimeConfigMap)
	if err == nil {
		state := stateFromConfigMap(stored.Data)
		return &state, nil
	}
	if !isNotFound(err) {
		return nil, fmt.Errorf("get runtime storage configuration: %w", err)
	}
	dep, err := s.cluster.getDeployment(ctx, s.cfg.RuntimeNamespace, s.cfg.RuntimeDeployment)
	if err != nil {
		return nil, fmt.Errorf("get audit deployment: %w", err)
	}
	state := &State{Driver: "sqlite"}
	for _, container := range dep.Spec.Template.Spec.Containers {
		if container.Name == s.cfg.RuntimeContainer {
			for _, env := range container.Env {
				if env.Name == "AUDIT_DB_DRIVER" {
					state.Driver = env.Value
					break
				}
			}
		}
	}
	state.Source = dep.Metadata.Annotations[sourceAnnotation]
	state.SecretName = dep.Metadata.Annotations[secretAnnotation]
	for _, container := range dep.Spec.Template.Spec.Containers {
		if container.Name != s.cfg.RuntimeContainer {
			continue
		}
		for _, env := range container.Env {
			if state.SecretName == "" && env.Name == "AUDIT_DB_URI" {
				state.SecretName = env.ValueFrom.SecretKeyRef.Name
				state.Source = "secret"
			}
		}
	}
	if ref := dep.Metadata.Annotations[instanceAnnotation]; ref != "" {
		namespace, name, ok := strings.Cut(ref, "/")
		if ok {
			state.Instance = &InstanceOption{Namespace: namespace, Name: name}
		}
	}
	return state, nil
}

func (s *Service) Save(ctx context.Context, delegatedToken string, req SaveRequest) error {
	token, legacy, err := s.authorizedToken(ctx, delegatedToken)
	if err != nil {
		return err
	}
	canConfigure := legacy
	if !legacy {
		canConfigure, err = s.reviewOperation(ctx, token, accessItem{
			ID:        "configure",
			Operation: "patchSecret",
			Params: map[string]string{
				"cluster": s.cfg.Cluster, "namespace": s.cfg.RuntimeNamespace,
				"name": s.cfg.RuntimeSecret,
			},
		})
		if err != nil {
			return err
		}
	}
	if !canConfigure {
		return errForbidden
	}

	storage := map[string]string{
		configDriver:     req.Driver,
		configSource:     "",
		configSecretName: "",
		configInstance:   "",
	}
	switch req.Driver {
	case "sqlite":
	case "postgres":
		secretName, instance, err := s.resolvePostgres(ctx, token, legacy, req)
		if err != nil {
			return err
		}
		storage[configSource] = req.Source
		storage[configSecretName] = secretName
		storage[configInstance] = instance
	default:
		return fmt.Errorf("%w: driver must be sqlite or postgres", errBadRequest)
	}
	if err := s.cluster.upsertConfigMap(
		ctx,
		s.cfg.RuntimeNamespace,
		s.cfg.RuntimeConfigMap,
		s.cfg.RuntimeDeployment,
		storage,
	); err != nil {
		return fmt.Errorf("save runtime storage configuration: %w", err)
	}
	patch := deploymentPatch{
		Metadata: patchMetadata{Annotations: map[string]string{
			revisionAnnotation: s.now().UTC().Format(time.RFC3339Nano),
		}},
	}
	patch.Spec.Template.Metadata.Annotations = map[string]string{
		revisionAnnotation: s.now().UTC().Format(time.RFC3339Nano),
	}
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	if err := s.cluster.patchDeployment(ctx, s.cfg.RuntimeNamespace, s.cfg.RuntimeDeployment, data); err != nil {
		return fmt.Errorf("update audit deployment: %w", err)
	}
	return nil
}

// Resolve applies the durable runtime configuration, when present, to cfg.
// It returns the original cfg for Helm-only installations.
func (s *Service) Resolve(ctx context.Context, cfg config.Config) (config.Config, error) {
	stored, err := s.cluster.getConfigMap(
		ctx, s.cfg.RuntimeNamespace, s.cfg.RuntimeConfigMap,
	)
	if isNotFound(err) {
		initial, stateErr := s.currentState(ctx)
		if stateErr != nil {
			return cfg, stateErr
		}
		if err := s.cluster.upsertConfigMap(
			ctx,
			s.cfg.RuntimeNamespace,
			s.cfg.RuntimeConfigMap,
			s.cfg.RuntimeDeployment,
			configMapData(*initial),
		); err != nil {
			return cfg, fmt.Errorf("migrate runtime storage configuration: %w", err)
		}
		return s.resolveState(ctx, *initial, cfg)
	}
	if err != nil {
		return cfg, fmt.Errorf("get runtime storage configuration: %w", err)
	}
	state := stateFromConfigMap(stored.Data)
	return s.resolveState(ctx, state, cfg)
}

func (s *Service) resolveState(
	ctx context.Context,
	state State,
	cfg config.Config,
) (config.Config, error) {
	switch state.Driver {
	case "sqlite":
		cfg.DBDriver = "sqlite"
		cfg.DBURI = ""
		return cfg, nil
	case "postgres":
		cfg.DBDriver = "postgres"
		cfg.DBURI = ""
		if state.SecretName == "" {
			return cfg, errors.New("runtime storage configuration is missing secretName")
		}
		secret, err := s.cluster.getSecret(
			ctx, s.cfg.RuntimeNamespace, state.SecretName,
		)
		if err != nil {
			return cfg, fmt.Errorf("read runtime storage Secret: %w", err)
		}
		uri, err := decodeSecretURI(secret)
		if err != nil {
			return cfg, err
		}
		cfg.DBURI = uri
		return cfg, nil
	default:
		return cfg, fmt.Errorf("runtime storage configuration has invalid driver %q", state.Driver)
	}
}

func configMapData(state State) map[string]string {
	ref := ""
	if state.Instance != nil {
		ref = state.Instance.Namespace + "/" + state.Instance.Name
	}
	return map[string]string{
		configDriver:     state.Driver,
		configSource:     state.Source,
		configSecretName: state.SecretName,
		configInstance:   ref,
	}
}

func stateFromConfigMap(data map[string]string) State {
	state := State{Driver: data[configDriver]}
	state.Source = data[configSource]
	state.SecretName = data[configSecretName]
	if ref := data[configInstance]; ref != "" {
		namespace, name, ok := strings.Cut(ref, "/")
		if ok {
			state.Instance = &InstanceOption{Namespace: namespace, Name: name}
		}
	}
	return state
}

// authorizedToken uses the delegated caller token when the host provides one.
// Older OpenEverest releases did not forward it; on those releases the service
// token is accepted only while /permissions confirms RBAC is disabled.
func (s *Service) authorizedToken(
	ctx context.Context,
	delegatedToken string,
) (token string, legacy bool, err error) {
	if delegatedToken != "" {
		return delegatedToken, false, nil
	}
	if s.serviceToken == nil {
		return "", false, errUnauthorized
	}
	token, err = s.serviceToken(ctx)
	if err != nil {
		return "", false, fmt.Errorf("%w: get OpenEverest service token: %v", errUnauthorized, err)
	}
	var permissions struct {
		Enabled bool `json:"enabled"`
	}
	if err := s.hostJSON(ctx, token, http.MethodGet, "/v1/permissions", nil, &permissions); err != nil {
		return "", false, err
	}
	if permissions.Enabled {
		return "", false, errUnauthorized
	}
	return token, true, nil
}

func (s *Service) resolvePostgres(
	ctx context.Context,
	delegatedToken string,
	legacy bool,
	req SaveRequest,
) (secretName, instance string, err error) {
	switch req.Source {
	case "uri":
		if strings.TrimSpace(req.URI) == "" {
			return "", "", fmt.Errorf("%w: uri is required", errBadRequest)
		}
		secretName = s.cfg.RuntimeSecret
		if err := s.validateURI(ctx, req.URI); err != nil {
			return "", "", fmt.Errorf("%w: PostgreSQL connection failed: %v", errBadRequest, err)
		}
		if err := s.cluster.upsertSecret(ctx, s.cfg.RuntimeNamespace, secretName, []byte(req.URI)); err != nil {
			return "", "", fmt.Errorf("store PostgreSQL credentials: %w", err)
		}
	case "secret":
		secretName = strings.TrimSpace(req.SecretName)
		if secretName == "" {
			return "", "", fmt.Errorf("%w: secretName is required", errBadRequest)
		}
		if !legacy {
			allowed, err := s.reviewOperation(ctx, delegatedToken, accessItem{
				ID: "secret", Operation: "useSecret",
				Params: map[string]string{
					"cluster": s.cfg.Cluster, "namespace": s.cfg.RuntimeNamespace, "name": secretName,
				},
			})
			if err != nil {
				return "", "", err
			}
			if !allowed {
				return "", "", errForbidden
			}
		}
		stored, err := s.cluster.getSecret(ctx, s.cfg.RuntimeNamespace, secretName)
		if err != nil {
			return "", "", fmt.Errorf("read PostgreSQL Secret: %w", err)
		}
		uri, err := decodeSecretURI(stored)
		if err != nil {
			return "", "", fmt.Errorf("%w: %v", errBadRequest, err)
		}
		if err := s.validateURI(ctx, uri); err != nil {
			return "", "", fmt.Errorf("%w: PostgreSQL connection failed: %v", errBadRequest, err)
		}
	case "instance":
		namespace, name := strings.TrimSpace(req.InstanceNamespace), strings.TrimSpace(req.InstanceName)
		if namespace == "" || name == "" {
			return "", "", fmt.Errorf("%w: instanceNamespace and instanceName are required", errBadRequest)
		}
		connection, err := s.getInstanceConnection(ctx, delegatedToken, namespace, name)
		if err != nil {
			return "", "", err
		}
		if connection.Type != "postgresql" && !strings.Contains(connection.Provider, "postgres") {
			return "", "", fmt.Errorf("%w: selected instance is not PostgreSQL", errBadRequest)
		}
		if err := s.validateURI(ctx, connection.URI); err != nil {
			return "", "", fmt.Errorf("%w: PostgreSQL connection failed: %v", errBadRequest, err)
		}
		secretName = s.cfg.RuntimeSecret
		if err := s.cluster.upsertSecret(ctx, s.cfg.RuntimeNamespace, secretName, []byte(connection.URI)); err != nil {
			return "", "", fmt.Errorf("store PostgreSQL credentials: %w", err)
		}
		instance = namespace + "/" + name
	default:
		return "", "", fmt.Errorf("%w: source must be uri, secret, or instance", errBadRequest)
	}
	return secretName, instance, nil
}

func (s *Service) listPostgresInstances(
	ctx context.Context,
	delegatedToken string,
) ([]InstanceOption, error) {
	var namespaces []string
	if err := s.hostJSON(ctx, delegatedToken, http.MethodGet,
		"/v1/clusters/"+url.PathEscape(s.cfg.Cluster)+"/namespaces", nil, &namespaces); err != nil {
		return nil, err
	}
	options := []InstanceOption{}
	for _, namespace := range namespaces {
		var list struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					ProviderRef struct {
						Name string `json:"name"`
					} `json:"providerRef"`
				} `json:"spec"`
				Status struct {
					Conditions []struct {
						Type   string `json:"type"`
						Status string `json:"status"`
					} `json:"conditions"`
				} `json:"status"`
			} `json:"items"`
		}
		endpoint := "/v1/clusters/" + url.PathEscape(s.cfg.Cluster) +
			"/namespaces/" + url.PathEscape(namespace) + "/instances"
		if err := s.hostJSON(ctx, delegatedToken, http.MethodGet, endpoint, nil, &list); err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			if !strings.Contains(strings.ToLower(item.Spec.ProviderRef.Name), "postgres") {
				continue
			}
			ready := false
			for _, condition := range item.Status.Conditions {
				if condition.Type == "Ready" && condition.Status == "True" {
					ready = true
				}
			}
			options = append(options, InstanceOption{
				Namespace: namespace, Name: item.Metadata.Name,
				Provider: item.Spec.ProviderRef.Name, Ready: ready,
			})
		}
	}
	slices.SortFunc(options, func(a, b InstanceOption) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return options, nil
}

type connection struct {
	URI      string `json:"uri"`
	Provider string `json:"provider"`
	Type     string `json:"type"`
}

func (s *Service) getInstanceConnection(
	ctx context.Context, token, namespace, name string,
) (*connection, error) {
	var result connection
	endpoint := "/v1/clusters/" + url.PathEscape(s.cfg.Cluster) +
		"/namespaces/" + url.PathEscape(namespace) +
		"/instances/" + url.PathEscape(name) + "/connection"
	if err := s.hostJSON(ctx, token, http.MethodGet, endpoint, nil, &result); err != nil {
		return nil, fmt.Errorf("get instance connection: %w", err)
	}
	if result.URI == "" {
		return nil, fmt.Errorf("%w: selected instance has no connection URI", errBadRequest)
	}
	return &result, nil
}

type accessItem struct {
	ID        string            `json:"id"`
	Operation string            `json:"operation"`
	Params    map[string]string `json:"params"`
}

func (s *Service) reviewOperation(
	ctx context.Context, token string, item accessItem,
) (bool, error) {
	var response struct {
		Items []struct {
			Decision string `json:"decision"`
			Scope    string `json:"scope"`
		} `json:"items"`
	}
	body := struct {
		Items []accessItem `json:"items"`
	}{Items: []accessItem{item}}
	data, err := json.Marshal(body)
	if err != nil {
		return false, err
	}
	if err := s.hostJSON(ctx, token, http.MethodPost, "/v1/self-access-reviews", data, &response); err != nil {
		return false, fmt.Errorf("review access: %w", err)
	}
	return len(response.Items) == 1 &&
		(response.Items[0].Decision == "allowed" || response.Items[0].Scope == "all"), nil
}

func (s *Service) hostJSON(
	ctx context.Context, token, method, endpoint string, body []byte, out any,
) error {
	req, err := http.NewRequestWithContext(ctx, method,
		s.cfg.Core.URL+endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w; %s", err, s.cfg.Core.URLHint())
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var failure struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		_ = json.Unmarshal(data, &failure)
		message := failure.Message
		if message == "" {
			message = failure.Error
		}
		if message == "" {
			message = strings.TrimSpace(string(data))
		}
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return fmt.Errorf("%w: OpenEverest: %s", errUnauthorized, message)
		case http.StatusForbidden:
			return fmt.Errorf("%w: OpenEverest: %s", errForbidden, message)
		default:
			return fmt.Errorf("OpenEverest returned %d: %s", resp.StatusCode, message)
		}
	}
	return json.Unmarshal(data, out)
}

type patchMetadata struct {
	Annotations map[string]string `json:"annotations"`
}

type deploymentPatch struct {
	Metadata patchMetadata `json:"metadata"`
	Spec     patchSpec     `json:"spec,omitempty"`
}

type patchSpec struct {
	Template struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct{} `json:"spec"`
	} `json:"template"`
}

func decodeSecretURI(item *secret) (string, error) {
	encoded, ok := item.Data["uri"]
	if !ok || encoded == "" {
		return "", errors.New(`Secret must contain the "uri" key`)
	}
	value, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", errors.New("Secret uri is not valid base64")
	}
	return string(value), nil
}

var (
	errUnauthorized = errors.New("unauthorized")
	errForbidden    = errors.New("insufficient permissions")
	errBadRequest   = errors.New("invalid storage settings")
)
