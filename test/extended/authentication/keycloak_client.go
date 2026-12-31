package authentication

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
)

type keycloakClient struct {
	realm    string
	client   *http.Client
	adminURL *url.URL

	accessToken string
	idToken     string
}

func keycloakClientFor(keycloakURL string) (*keycloakClient, error) {
	baseURL, err := url.Parse(keycloakURL)
	if err != nil {
		return nil, fmt.Errorf("parsing url: %w", err)
	}

	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
		Proxy: http.ProxyFromEnvironment,
	}

	return &keycloakClient{
		realm: "master",
		client: &http.Client{
			Transport: transport,
			// Bound every Keycloak call so a stalled response cannot hang
			// CreateGroups workers (and thus wg.Wait) until the job timeout.
			Timeout: 2 * time.Minute,
		},
		adminURL: baseURL.JoinPath("admin", "realms", "master"),
	}, nil
}

type group struct {
	Name string `json:"name"`
}

func (kc *keycloakClient) CreateGroup(name string) error {
	groupURL := kc.adminURL.JoinPath("groups")

	group := group{
		Name: name,
	}

	groupBytes, err := json.Marshal(group)
	if err != nil {
		return fmt.Errorf("marshalling group configuration %v", group)
	}

	resp, err := kc.DoRequest(http.MethodPost, groupURL.String(), runtime.ContentTypeJSON, true, bytes.NewBuffer(groupBytes))
	if err != nil {
		return fmt.Errorf("sending POST request to %q to create group %s", groupURL.String(), name)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		// If the group already exists (409 Conflict), that's fine - we can reuse it
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed creating group %q: %s - %s", name, resp.Status, respBytes)
	}

	return nil
}

// bulkGroupCreationChunkSize is the number of groups created between admin
// session refreshes. A single access token lifetime comfortably covers one
// chunk even on slow clusters.
const bulkGroupCreationChunkSize = 100

// bulkGroupCreationWorkers bounds the concurrency used within a chunk.
const bulkGroupCreationWorkers = 10

// CreateGroups bulk-creates the given groups in chunks with bounded
// concurrency. reauth is invoked before each chunk to refresh the admin
// session because creating large group sets can outlive a single access
// token. It tolerates groups that already exist, like CreateGroup does.
func (kc *keycloakClient) CreateGroups(names []string, reauth func() error) error {
	for start := 0; start < len(names); start += bulkGroupCreationChunkSize {
		end := min(start+bulkGroupCreationChunkSize, len(names))
		chunk := names[start:end]

		if reauth != nil {
			if err := reauth(); err != nil {
				return fmt.Errorf("refreshing keycloak admin session: %w", err)
			}
		}

		var mu sync.Mutex
		var errs []error
		var wg sync.WaitGroup
		sem := make(chan struct{}, bulkGroupCreationWorkers)
		for _, name := range chunk {
			wg.Add(1)
			sem <- struct{}{}
			go func(name string) {
				defer wg.Done()
				defer func() { <-sem }()
				if err := kc.CreateGroup(name); err != nil {
					mu.Lock()
					defer mu.Unlock()
					errs = append(errs, err)
				}
			}(name)
		}
		wg.Wait()

		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("creating groups %q..%q in bulk: %w", chunk[0], chunk[len(chunk)-1], err)
		}
	}

	return nil
}

type user struct {
	Username      string       `json:"username"`
	Email         string       `json:"email"`
	Enabled       bool         `json:"enabled"`
	EmailVerified bool         `json:"emailVerified"`
	Groups        []string     `json:"groups"`
	Credentials   []credential `json:"credentials"`
}

type credential struct {
	Temporary bool           `json:"temporary"`
	Type      credentialType `json:"type"`
	Value     string         `json:"value"`
}

type credentialType string

const (
	credentialTypePassword credentialType = "password"
)

func (kc *keycloakClient) CreateUser(username, password string, groups ...string) error {
	return kc.CreateUserWithEmail(username, fmt.Sprintf("%s@payload.openshift.io", username), password, groups...)
}

func (kc *keycloakClient) CreateUserWithEmail(username, email, password string, groups ...string) error {
	userURL := kc.adminURL.JoinPath("users")

	user := user{
		Username:      username,
		Email:         email,
		Enabled:       true,
		EmailVerified: true,
		Groups:        groups,
		Credentials: []credential{
			{
				Temporary: false,
				Type:      credentialTypePassword,
				Value:     password,
			},
		},
	}

	userBytes, err := json.Marshal(user)
	if err != nil {
		return fmt.Errorf("marshalling user configuration for %q: %w", username, err)
	}

	resp, err := kc.DoRequest(http.MethodPost, userURL.String(), runtime.ContentTypeJSON, true, bytes.NewBuffer(userBytes))
	if err != nil {
		return fmt.Errorf("sending POST request to %q to create user %q: %w", userURL.String(), username, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed creating user %q: %s - %s", username, resp.Status, respBytes)
	}

	return nil
}

type authenticationResponse struct {
	AccessToken      string `json:"access_token"`
	IDToken          string `json:"id_token"`
	Error            string `json:"error,omitempty"`
	ErrorDescription string `json:"error_description,omitempty"`
}

func (kc *keycloakClient) Authenticate(clientID, username, password string) error {
	data := url.Values{}
	data.Set("username", username)
	data.Set("password", password)
	data.Set("grant_type", "password")
	data.Set("client_id", clientID)
	data.Set("scope", "openid")

	tokenURL := *kc.adminURL
	tokenURL.Path = fmt.Sprintf("/realms/%s/protocol/openid-connect/token", kc.realm)

	resp, err := kc.DoRequest(http.MethodPost, tokenURL.String(), "application/x-www-form-urlencoded", false, bytes.NewBuffer([]byte(data.Encode())))
	if err != nil {
		return fmt.Errorf("authenticating as user %q: %w", username, err)
	}
	defer resp.Body.Close()

	respBody := &authenticationResponse{}

	err = json.NewDecoder(resp.Body).Decode(respBody)
	if err != nil {
		return fmt.Errorf("unmarshalling response data: %w", err)
	}

	if respBody.Error != "" {
		return fmt.Errorf("%s: %s", respBody.Error, respBody.ErrorDescription)
	}

	kc.accessToken = respBody.AccessToken
	kc.idToken = respBody.IDToken

	return nil
}

func (kc *keycloakClient) DoRequest(method, url, contentType string, authenticated bool, body io.Reader) (*http.Response, error) {
	if len(kc.accessToken) == 0 && authenticated {
		panic("must authenticate before calling keycloakClient.DoRequest")
	}

	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}

	if authenticated {
		req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", kc.accessToken))
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", runtime.ContentTypeJSON)

	return kc.client.Do(req)
}

func (kc *keycloakClient) RegenerateClientSecret(id string) (string, error) {
	regenURL := *kc.adminURL
	regenURL.Path += fmt.Sprintf("/clients/%s/client-secret", id)

	resp, err := kc.DoRequest(http.MethodPost, regenURL.String(), runtime.ContentTypeJSON, true, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("regenerating client %q secret failed: %s - %s", id, resp.Status, respBytes)
	}

	secret := map[string]string{}
	if err = json.Unmarshal(respBytes, &secret); err != nil {
		return "", err
	}

	secretVal, ok := secret["value"]
	if !ok {
		return "", fmt.Errorf("failed to retrieve new secret for client %q", id)
	}

	return secretVal, nil
}

func (kc *keycloakClient) UpdateClientAccessTokenTimeout(id string, timeout int32) error {
	return kc.UpdateClientRaw(id, map[string]any{
		"attributes": map[string]any{
			"access.token.lifespan": strconv.FormatInt(int64(timeout), 10),
		},
	})
}

func (kc *keycloakClient) UpdateClientRaw(id string, changes map[string]any) error {
	existing, err := kc.GetClientRaw(id)
	if err != nil {
		return err
	}

	// Shallow-merge top-level fields, deep-merge "attributes" to avoid clobbering.
	for k, v := range changes {
		if k == "attributes" {
			if changesAttrs, ok := v.(map[string]any); ok {
				existingAttrs, _ := existing["attributes"].(map[string]any)
				if existingAttrs == nil {
					existingAttrs = make(map[string]any)
				}
				maps.Copy(existingAttrs, changesAttrs)
				existing["attributes"] = existingAttrs
				continue
			}
		}
		existing[k] = v
	}

	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(existing); err != nil {
		return err
	}

	clientURL := *kc.adminURL
	clientURL.Path += fmt.Sprintf("/clients/%s", id)
	resp, err := kc.DoRequest(http.MethodPut, clientURL.String(), runtime.ContentTypeJSON, true, &body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed updating client %q: %s - %s", id, resp.Status, respBytes)
	}
	return nil
}

func (kc *keycloakClient) GetClientRaw(id string) (map[string]any, error) {
	clientURL := *kc.adminURL
	clientURL.Path += fmt.Sprintf("/clients/%s", id)

	resp, err := kc.DoRequest(http.MethodGet, clientURL.String(), runtime.ContentTypeJSON, true, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("getting client %q failed: %s - %s", id, resp.Status, respBytes)
	}

	result := map[string]any{}
	err = json.Unmarshal(respBytes, &result)
	return result, err
}

func (kc *keycloakClient) AccessToken() string {
	return kc.accessToken
}

func (kc *keycloakClient) IdToken() string {
	return kc.idToken
}

func (kc *keycloakClient) ConfigureClient(clientId string) error {
	client, err := kc.GetClientByClientID(clientId)
	if err != nil {
		return fmt.Errorf("getting client %q: %w", clientId, err)
	}

	if err := kc.CreateClientGroupMapper(client.ID, "test-groups-mapper", "groups"); err != nil {
		return fmt.Errorf("creating group mapper for client %q: %w", clientId, err)
	}

	if err := kc.CreateClientAudienceMapper(client.ID, "test-aud-mapper"); err != nil {
		return fmt.Errorf("creating audience mapper for client %q: %w", clientId, err)
	}

	return nil
}

// externalClaimsKeycloakClientID is a dedicated Keycloak client used by external claims
// sourcing tests. Unlike admin-cli (configured with groups in access/id tokens), this
// client only exposes groups via /userinfo so tests can prove groups were fetched
// from the external source rather than from the presented token.
const externalClaimsKeycloakClientID = "external-claims-cli"

// ConfigureClientForExternalClaims creates (if needed) and configures a client for
// external claims testing where groups are ONLY available via /userinfo, not in
// access/id tokens.
func (kc *keycloakClient) ConfigureClientForExternalClaims(clientId string) error {
	if err := kc.ensureClient(clientId); err != nil {
		return fmt.Errorf("ensuring client %q: %w", clientId, err)
	}

	if err := kc.EnableDirectAccessGrants(clientId); err != nil {
		return fmt.Errorf("enabling direct access grants for client %q: %w", clientId, err)
	}

	client, err := kc.GetClientByClientID(clientId)
	if err != nil {
		return fmt.Errorf("getting client %q: %w", clientId, err)
	}

	if err := kc.CreateClientGroupMapperUserInfoOnly(client.ID, "external-claims-groups-mapper", "groups"); err != nil {
		return fmt.Errorf("creating external claims group mapper for client %q: %w", clientId, err)
	}

	if err := kc.CreateClientAudienceMapper(client.ID, "external-claims-aud-mapper"); err != nil {
		return fmt.Errorf("creating audience mapper for client %q: %w", clientId, err)
	}

	return nil
}

// ensureClient creates a public OpenID client if it does not already exist.
func (kc *keycloakClient) ensureClient(clientID string) error {
	if _, err := kc.GetClientByClientID(clientID); err == nil {
		return nil
	}

	clientsURL := *kc.adminURL
	clientsURL.Path += "/clients"

	payload := map[string]any{
		"clientId":                     clientID,
		"name":                         clientID,
		"enabled":                      true,
		"publicClient":                 true,
		"directAccessGrantsEnabled":    true,
		"standardFlowEnabled":          false,
		"implicitFlowEnabled":          false,
		"serviceAccountsEnabled":       false,
		"authorizationServicesEnabled": false,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshalling client configuration: %w", err)
	}

	resp, err := kc.DoRequest(http.MethodPost, clientsURL.String(), runtime.ContentTypeJSON, true, bytes.NewBuffer(body))
	if err != nil {
		return fmt.Errorf("creating client %q: %w", clientID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed creating client %q: %s - %s", clientID, resp.Status, respBytes)
	}

	return nil
}

// EnsureConfidentialServiceAccountClient creates a confidential OpenID client
// with a service account (if it does not already exist) and returns its client
// secret. Such a client can obtain tokens via the OAuth2 client credentials
// grant, which is how external claims sources authenticate when
// authentication.type is ClientCredential (e.g. Microsoft's Entra ID Graph API,
// where a separate app credential is needed to access the API).
func (kc *keycloakClient) EnsureConfidentialServiceAccountClient(clientID string) (string, error) {
	if _, err := kc.GetClientByClientID(clientID); err != nil {
		clientsURL := *kc.adminURL
		clientsURL.Path += "/clients"

		payload := map[string]any{
			"clientId":                     clientID,
			"name":                         clientID,
			"enabled":                      true,
			"publicClient":                 false,
			"serviceAccountsEnabled":       true,
			"directAccessGrantsEnabled":    false,
			"standardFlowEnabled":          false,
			"implicitFlowEnabled":          false,
			"authorizationServicesEnabled": false,
		}

		body, err := json.Marshal(payload)
		if err != nil {
			return "", fmt.Errorf("marshalling client configuration: %w", err)
		}

		resp, err := kc.DoRequest(http.MethodPost, clientsURL.String(), runtime.ContentTypeJSON, true, bytes.NewBuffer(body))
		if err != nil {
			return "", fmt.Errorf("creating client %q: %w", clientID, err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
			respBytes, _ := io.ReadAll(resp.Body)
			return "", fmt.Errorf("failed creating client %q: %s - %s", clientID, resp.Status, respBytes)
		}
	}

	client, err := kc.GetClientByClientID(clientID)
	if err != nil {
		return "", fmt.Errorf("getting client %q: %w", clientID, err)
	}

	raw, err := kc.GetClientRaw(client.ID)
	if err != nil {
		return "", fmt.Errorf("getting client %q: %w", clientID, err)
	}

	secret, _ := raw["secret"].(string)
	if secret == "" {
		return "", fmt.Errorf("client %q has no secret; expected a confidential client", clientID)
	}

	return secret, nil
}

// GetServiceAccountUserID returns the id of the service-account user that
// backs the given client. The service account user exists once the client has
// service accounts enabled.
func (kc *keycloakClient) GetServiceAccountUserID(clientID string) (string, error) {
	client, err := kc.GetClientByClientID(clientID)
	if err != nil {
		return "", fmt.Errorf("getting client %q: %w", clientID, err)
	}

	saURL := *kc.adminURL
	saURL.Path += fmt.Sprintf("/clients/%s/service-account-user", client.ID)
	resp, err := kc.DoRequest(http.MethodGet, saURL.String(), runtime.ContentTypeJSON, true, nil)
	if err != nil {
		return "", fmt.Errorf("getting service account user for client %q: %w", clientID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBytes, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("getting service account user for client %q failed: %s - %s", clientID, resp.Status, respBytes)
	}

	saUser := struct {
		ID string `json:"id"`
	}{}
	if err := json.NewDecoder(resp.Body).Decode(&saUser); err != nil {
		return "", fmt.Errorf("unmarshalling service account user for client %q: %w", clientID, err)
	}
	if saUser.ID == "" {
		return "", fmt.Errorf("service account user for client %q has no id", clientID)
	}

	return saUser.ID, nil
}

// GrantRealmManagementRoles grants the named realm-management roles to the
// service-account user of clientID. This allows tokens obtained via the
// client credentials grant to call the Admin REST API on behalf of that
// client, e.g. to read user group memberships (read-only roles like
// view-users).
//
// The roles are read from the realm's management client. That client is
// named "realm-management" only in non-master realms; the master realm's
// equivalent is "<realm>-realm" (e.g. "master-realm"), see Keycloak's
// RealmManager#setupRealmAdminManagement and ApplianceBootstrap.
func (kc *keycloakClient) GrantRealmManagementRoles(clientID string, roles ...string) error {
	saUserID, err := kc.GetServiceAccountUserID(clientID)
	if err != nil {
		return err
	}

	realmManagement, err := kc.GetClientByClientID(fmt.Sprintf("%s-realm", kc.realm))
	if err != nil {
		return fmt.Errorf("getting realm management client: %w", err)
	}

	rolesURL := *kc.adminURL
	rolesURL.Path += fmt.Sprintf("/clients/%s/roles", realmManagement.ID)
	resp, err := kc.DoRequest(http.MethodGet, rolesURL.String(), runtime.ContentTypeJSON, true, nil)
	if err != nil {
		return fmt.Errorf("listing realm-management roles: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("listing realm-management roles failed: %s - %s", resp.Status, respBytes)
	}

	type realmRole struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	allRoles := []realmRole{}
	if err := json.NewDecoder(resp.Body).Decode(&allRoles); err != nil {
		return fmt.Errorf("unmarshalling realm-management roles: %w", err)
	}

	roleIDs := map[string]string{}
	for _, role := range allRoles {
		roleIDs[role.Name] = role.ID
	}

	granted := []map[string]string{}
	for _, name := range roles {
		id, ok := roleIDs[name]
		if !ok {
			return fmt.Errorf("realm-management role %q not found", name)
		}
		granted = append(granted, map[string]string{"id": id, "name": name})
	}

	body, err := json.Marshal(granted)
	if err != nil {
		return fmt.Errorf("marshalling role mappings: %w", err)
	}

	mappingURL := *kc.adminURL
	mappingURL.Path += fmt.Sprintf("/users/%s/role-mappings/clients/%s", saUserID, realmManagement.ID)
	resp, err = kc.DoRequest(http.MethodPost, mappingURL.String(), runtime.ContentTypeJSON, true, bytes.NewBuffer(body))
	if err != nil {
		return fmt.Errorf("granting realm-management roles %v: %w", roles, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("granting realm-management roles %v failed: %s - %s", roles, resp.Status, respBytes)
	}

	return nil
}

type groupMapper struct {
	Name           string            `json:"name"`
	Protocol       protocol          `json:"protocol"`
	ProtocolMapper protocolMapper    `json:"protocolMapper"`
	Config         groupMapperConfig `json:"config"`
}

type protocol string

const (
	protocolOpenIDConnect protocol = "openid-connect"
)

type protocolMapper string

const (
	protocolMapperOpenIDConnectGroupMembership protocolMapper = "oidc-group-membership-mapper"
	protocolMapperOpenIDConnectAudience        protocolMapper = "oidc-audience-mapper"
)

type groupMapperConfig struct {
	FullPath           booleanString `json:"full.path"`
	IDTokenClaim       booleanString `json:"id.token.claim"`
	AccessTokenClaim   booleanString `json:"access.token.claim"`
	UserInfoTokenClaim booleanString `json:"userinfo.token.claim"`
	ClaimName          string        `json:"claim.name"`
}

type booleanString string

const (
	booleanStringTrue  booleanString = "true"
	booleanStringFalse booleanString = "false"
)

func (kc *keycloakClient) CreateClientGroupMapper(clientId, name, claim string) error {
	return kc.createClientGroupMapperWithConfig(clientId, name, claim, true, true, true)
}

// CreateClientGroupMapperUserInfoOnly creates a group mapper that only includes groups in userinfo, not in access/id tokens
// This is useful for testing external claims sourcing where groups should only come from the external source
func (kc *keycloakClient) CreateClientGroupMapperUserInfoOnly(clientId, name, claim string) error {
	return kc.createClientGroupMapperWithConfig(clientId, name, claim, false, false, true)
}

func (kc *keycloakClient) createClientGroupMapperWithConfig(clientId, name, claim string, idToken, accessToken, userInfoToken bool) error {
	mappersURL := *kc.adminURL
	mappersURL.Path += fmt.Sprintf("/clients/%s/protocol-mappers/models", clientId)

	mapper := &groupMapper{
		Name:           name,
		Protocol:       protocolOpenIDConnect,
		ProtocolMapper: protocolMapperOpenIDConnectGroupMembership,
		Config: groupMapperConfig{
			FullPath:           booleanStringFalse,
			IDTokenClaim:       booleanString(fmt.Sprintf("%t", idToken)),
			AccessTokenClaim:   booleanString(fmt.Sprintf("%t", accessToken)),
			UserInfoTokenClaim: booleanString(fmt.Sprintf("%t", userInfoToken)),
			ClaimName:          claim,
		},
	}

	mapperBytes, err := json.Marshal(mapper)
	if err != nil {
		return err
	}

	// Keycloak does not return the object on successful create so there's no need to attempt to retrieve it from the response
	resp, err := kc.DoRequest(http.MethodPost, mappersURL.String(), runtime.ContentTypeJSON, true, bytes.NewBuffer(mapperBytes))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed creating mapper %q: %s %s", name, resp.Status, respBytes)
	}

	return nil
}

type audienceMapper struct {
	Name           string               `json:"name"`
	Protocol       protocol             `json:"protocol"`
	ProtocolMapper protocolMapper       `json:"protocolMapper"`
	Config         audienceMapperConfig `json:"config"`
}

type audienceMapperConfig struct {
	IDTokenClaim            booleanString `json:"id.token.claim"`
	AccessTokenClaim        booleanString `json:"access.token.claim"`
	IntrospectionTokenClaim booleanString `json:"introspection.token.claim"`
	IncludedClientAudience  string        `json:"included.client.audience"`
	IncludedCustomAudience  string        `json:"included.custom.audience"`
	LightweightClaim        booleanString `json:"lightweight.claim"`
}

func (kc *keycloakClient) CreateClientAudienceMapper(clientId, name string) error {
	mappersURL := *kc.adminURL
	mappersURL.Path += fmt.Sprintf("/clients/%s/protocol-mappers/models", clientId)

	mapper := &audienceMapper{
		Name:           name,
		Protocol:       protocolOpenIDConnect,
		ProtocolMapper: protocolMapperOpenIDConnectAudience,
		Config: audienceMapperConfig{
			IDTokenClaim:            booleanStringFalse,
			AccessTokenClaim:        booleanStringTrue,
			IntrospectionTokenClaim: booleanStringTrue,
			IncludedClientAudience:  "admin-cli",
			LightweightClaim:        booleanStringFalse,
		},
	}

	mapperBytes, err := json.Marshal(mapper)
	if err != nil {
		return err
	}

	// Keycloak does not return the object on successful create so there's no need to attempt to retrieve it from the response
	resp, err := kc.DoRequest(http.MethodPost, mappersURL.String(), runtime.ContentTypeJSON, true, bytes.NewBuffer(mapperBytes))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed creating mapper %q: %s %s", name, resp.Status, respBytes)
	}

	return nil
}

type client struct {
	ClientID                  string   `json:"clientId"`
	ID                        string   `json:"id"`
	RedirectURIs              []string `json:"redirectUris"`
	DirectAccessGrantsEnabled bool     `json:"directAccessGrantsEnabled"`
}

// ListClients retrieves all clients
func (kc *keycloakClient) ListClients() ([]client, error) {
	clientsURL := *kc.adminURL
	clientsURL.Path += "/clients"

	resp, err := kc.DoRequest(http.MethodGet, clientsURL.String(), runtime.ContentTypeJSON, true, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing clients failed: %s", resp.Status)
	}

	clients := []client{}
	err = json.NewDecoder(resp.Body).Decode(&clients)
	if err != nil {
		return nil, fmt.Errorf("unmarshalling response data: %w", err)
	}

	return clients, err
}

func (kc *keycloakClient) GetClientByClientID(clientID string) (*client, error) {
	clients, err := kc.ListClients()
	if err != nil {
		return nil, err
	}

	for _, c := range clients {
		if c.ClientID == clientID {
			return &c, nil
		}
	}

	return nil, fmt.Errorf("client with clientID %q not found", clientID)
}

// EnableDirectAccessGrants enables the Direct Access Grants (password grant) flow for a client.
// Uses UpdateClientRaw so only this field is merged into the existing Keycloak client config.
func (kc *keycloakClient) EnableDirectAccessGrants(clientID string) error {
	client, err := kc.GetClientByClientID(clientID)
	if err != nil {
		return fmt.Errorf("getting client %q: %w", clientID, err)
	}

	if client.DirectAccessGrantsEnabled {
		return nil
	}

	if err := kc.UpdateClientRaw(client.ID, map[string]any{
		"directAccessGrantsEnabled": true,
	}); err != nil {
		return fmt.Errorf("enabling direct access grants for client %q: %w", clientID, err)
	}

	return nil
}
