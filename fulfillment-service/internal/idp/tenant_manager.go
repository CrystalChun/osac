/*
Copyright (c) 2026 Red Hat Inc.

Licensed under the Apache License, Version 2.0 (the "License"); you may not use this file except in compliance with the
License. You may obtain a copy of the License at

  http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on an
"AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the specific
language governing permissions and limitations under the License.
*/

package idp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/osac-project/osac/fulfillment-service/internal/password"
)

// TenantManager handles the lifecycle of tenants in Keycloak.
type TenantManager struct {
	logger *slog.Logger
	client ClientInterface
}

type tenantCreateOrGetter interface {
	CreateOrGetTenant(ctx context.Context, tenant *Tenant) (*Tenant, bool, error)
}

// TenantManagerBuilder builds the manager.
type TenantManagerBuilder struct {
	logger *slog.Logger
	client ClientInterface
}

// NewTenantManager creates a builder for the tenant manager.
func NewTenantManager() *TenantManagerBuilder {
	return &TenantManagerBuilder{}
}

// SetLogger sets the logger.
func (b *TenantManagerBuilder) SetLogger(value *slog.Logger) *TenantManagerBuilder {
	b.logger = value
	return b
}

// SetClient sets the Keycloak client.
func (b *TenantManagerBuilder) SetClient(value ClientInterface) *TenantManagerBuilder {
	b.client = value
	return b
}

// Build creates the manager.
func (b *TenantManagerBuilder) Build() (result *TenantManager, err error) {
	if b.logger == nil {
		err = errors.New("logger is mandatory")
		return
	}
	if b.client == nil {
		err = errors.New("client is mandatory")
		return
	}

	result = &TenantManager{
		logger: b.logger,
		client: b.client,
	}
	return
}

// TenantConfig contains configuration for creating a tenant in the identity provider.
type TenantConfig struct {
	// Name is the unique identifier for the tenant
	Name string

	// DisplayName is the human-readable name
	DisplayName string

	// Enabled indicates whether the tenant should be enabled in the identity provider. Nil defaults to true.
	Enabled *bool

	// CreateBreakGlassAccount controls whether the tenant gets a break-glass account.
	CreateBreakGlassAccount bool

	// Domains is the list of e-mail domains associated with the tenant.
	Domains []string

	// BreakGlassUsername is the username for the break-glass account
	// If empty, defaults to "osac-break-glass"
	BreakGlassUsername string

	// BreakGlassEmail is the email for the break-glass account
	// If empty, defaults to "break-glass@{tenant-name}.osac.local"
	BreakGlassEmail string

	// BreakGlassPassword is the temporary password for the break-glass account.
	// The caller must generate and provide this; the IDP manager will not auto-generate one.
	BreakGlassPassword string
}

// BreakGlassCredentials contains the credentials for the break-glass account.
//
// SECURITY NOTES:
//   - Password is plaintext and MUST be handled securely
//   - DO NOT log the password
//   - Store in a secrets manager (Vault, Kubernetes Secrets, AWS Secrets Manager)
//   - Transmit only over TLS
//   - Clear from memory immediately after use
//   - Password is temporary and must be changed on first login
type BreakGlassCredentials struct {
	// UserID is the unique identifier for the break-glass user in the IdP
	UserID string

	// Username is the username for the break-glass account
	Username string

	// Email is the email address for the break-glass account
	Email string

	// Password is the temporary password that must be changed on first login.
	// This field is intentionally excluded from JSON marshaling to prevent
	// accidental logging or exposure.
	Password string `json:"-"`
}

// CreateTenant creates a complete IdP tenant setup with a break-glass account.
// Returns the break-glass account credentials and error.
func (m *TenantManager) CreateTenant(ctx context.Context, config *TenantConfig) (*BreakGlassCredentials, error) {
	return m.createOrUpdateTenant(ctx, config)
}

// CreateOrUpdateTenant ensures the IdP tenant and its controller-owned
// break-glass account exist and agree with the password supplied by the
// fulfillment Secret.
func (m *TenantManager) CreateOrUpdateTenant(ctx context.Context, config *TenantConfig) (*BreakGlassCredentials, error) {
	return m.createOrUpdateTenant(ctx, config)
}

func (m *TenantManager) createOrUpdateTenant(ctx context.Context, config *TenantConfig) (*BreakGlassCredentials, error) {
	if config == nil {
		return nil, errors.New("TenantConfig is mandatory")
	}

	m.logger.InfoContext(ctx, "Creating IdP tenant",
		slog.String("tenant", config.Name),
	)

	var (
		// Track if this invocation created the tenant. An adopted tenant must
		// never be deleted if a later repair step fails.
		tenantCreated bool
		credentials   *BreakGlassCredentials
		err           error
	)

	// Defer cleanup on error
	defer func() {
		if err != nil {
			m.logger.ErrorContext(ctx, "Error creating tenant in IdP",
				slog.String("tenant", config.Name),
				slog.Any("error", err),
			)
			m.rollback(ctx, config.Name, tenantCreated)
		}
	}()

	// Step 1: Create the tenant in the IdP
	enabled := true
	if config.Enabled != nil {
		enabled = *config.Enabled
	}
	tenant := &Tenant{
		Name:        config.Name,
		DisplayName: config.DisplayName,
		Enabled:     enabled,
		Domains:     config.Domains,
	}
	createdTenant, created, err := m.createOrGetTenant(ctx, tenant)
	if err != nil {
		return nil, fmt.Errorf("failed to create tenant in IdP: %w", err)
	}
	tenantCreated = created
	m.logger.InfoContext(ctx, "Tenant created in IdP",
		slog.String("tenant", createdTenant.Name),
	)
	if !config.CreateBreakGlassAccount {
		return nil, nil
	}

	// Step 2: Ensure the break-glass account. The same path handles both a
	// newly created tenant and a tenant adopted after a previous attempt.
	credentials, err = m.ensureBreakGlassAccount(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to create break-glass account: %w", err)
	}

	m.logger.InfoContext(ctx, "IdP tenant created successfully",
		slog.String("tenant", createdTenant.Name),
	)
	return credentials, nil
}

func (m *TenantManager) createOrGetTenant(ctx context.Context, tenant *Tenant) (*Tenant, bool, error) {
	if client, ok := m.client.(tenantCreateOrGetter); ok {
		return client.CreateOrGetTenant(ctx, tenant)
	}
	created, err := m.client.CreateTenant(ctx, tenant)
	return created, true, err
}

// UpdateTenant updates an existing tenant in the identity provider. It fetches the current
// tenant by name, applies the updated domains, and sends the update to the IdP.
func (m *TenantManager) UpdateTenant(ctx context.Context, name string, domains []string) error {
	if name == "" {
		return errors.New("tenant name is mandatory")
	}

	m.logger.InfoContext(ctx, "Updating IdP tenant domains",
		slog.String("tenant", name),
	)

	tenant, err := m.client.GetTenant(ctx, name)
	if err != nil {
		return fmt.Errorf("failed to get tenant from IdP for update: %w", err)
	}
	if tenant == nil {
		return fmt.Errorf("tenant '%s' not found in IdP", name)
	}

	currentDomains := slices.Clone(tenant.Domains)
	desiredDomains := slices.Clone(domains)
	slices.Sort(currentDomains)
	slices.Sort(desiredDomains)
	if slices.Equal(currentDomains, desiredDomains) {
		m.logger.DebugContext(ctx, "IdP tenant domains already up to date, skipping update",
			slog.String("tenant", name),
		)
		return nil
	}

	tenant.Domains = domains
	_, err = m.client.UpdateTenant(ctx, tenant)
	if err != nil {
		return fmt.Errorf("failed to update tenant in IdP: %w", err)
	}

	m.logger.InfoContext(ctx, "IdP tenant domains updated successfully",
		slog.String("tenant", name),
	)
	return nil
}

// rollback performs cleanup by deleting the tenant from the IdP.
// Deleting the IdP tenant will cascade-delete all resources within it (users, roles, etc.).
func (m *TenantManager) rollback(ctx context.Context, tenantName string, deleteTenant bool) {
	if !deleteTenant {
		return
	}

	// Use a fresh context for cleanup so rollback succeeds even if
	// the original context was cancelled or timed out.
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	m.logger.WarnContext(ctx, "Rolling back tenant creation in IdP",
		slog.String("tenant", tenantName),
	)

	// Delete tenant from IdP (cascade-deletes all users and resources within it)
	if err := m.client.DeleteTenant(cleanupCtx, tenantName); err != nil {
		m.logger.ErrorContext(ctx, "Failed to rollback tenant creation in IdP",
			slog.String("tenant", tenantName),
			slog.Any("error", err),
		)
	} else {
		m.logger.InfoContext(ctx, "Rolled back tenant creation in IdP",
			slog.String("tenant", tenantName),
		)
	}
}

// BreakGlassUsername returns the default username for a tenant's break-glass account.
func BreakGlassUsername(tenant string) string {
	return tenant + "-osac-break-glass"
}

// BreakGlassEmail returns the default email for a tenant's break-glass account.
func BreakGlassEmail(tenant string) string {
	return fmt.Sprintf("break-glass@%s.osac.local", tenant)
}

func (m *TenantManager) ensureBreakGlassAccount(ctx context.Context, config *TenantConfig) (*BreakGlassCredentials, error) {
	username := config.BreakGlassUsername
	if username == "" {
		username = BreakGlassUsername(config.Name)
	}
	email := config.BreakGlassEmail
	if email == "" {
		email = BreakGlassEmail(config.Name)
	}
	pw := config.BreakGlassPassword
	if pw == "" {
		var err error
		pw, err = password.Generate()
		if err != nil {
			return nil, fmt.Errorf("failed to generate break-glass password: %w", err)
		}
	}

	user, err := m.client.GetUserByUsername(ctx, config.Name, username)
	if err != nil {
		return nil, fmt.Errorf("failed to find break-glass account: %w", err)
	}
	if user == nil {
		user, err = m.client.CreateUser(ctx, config.Name, &User{
			Username: username, Email: email, EmailVerified: true, Enabled: true,
			FirstName: "OSAC", LastName: "Break-Glass",
			Credentials: []*Credential{{Type: "password", Value: pw, Temporary: true}},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create break-glass account: %w", err)
		}
	} else {
		if user.ID == "" || user.Username != username || user.Email != email ||
			user.FirstName != "OSAC" || user.LastName != "Break-Glass" {
			return nil, fmt.Errorf("existing user %q is not the controller-owned break-glass account", username)
		}
		members, listErr := m.client.ListUsers(ctx, config.Name)
		if listErr != nil {
			return nil, fmt.Errorf("failed to verify break-glass organization membership: %w", listErr)
		}
		member := false
		for _, candidate := range members {
			if candidate != nil && candidate.ID == user.ID {
				member = true
				break
			}
		}
		if !member {
			if err = m.client.AddUserToOrganization(ctx, config.Name, user.ID); err != nil {
				return nil, fmt.Errorf("failed to ensure break-glass organization membership: %w", err)
			}
		}
	}
	// Also reset after a raced CreateUser conflict: the create response does
	// not identify whether it created or adopted the realm user.
	if err = m.client.UpdateUserPassword(ctx, user.ID, pw); err != nil {
		return nil, fmt.Errorf("failed to reset break-glass password: %w", err)
	}

	return &BreakGlassCredentials{UserID: user.ID, Username: username, Email: email, Password: pw}, nil
}

// DeleteTenant deletes a tenant from the IdP and all of its resources.
func (m *TenantManager) DeleteTenant(ctx context.Context, tenantName string) error {
	m.logger.InfoContext(ctx, "Deleting tenant from IdP",
		slog.String("tenant", tenantName),
	)

	err := m.client.DeleteTenant(ctx, tenantName)
	if err != nil {
		return fmt.Errorf("failed to delete tenant from IdP: %w", err)
	}

	m.logger.InfoContext(ctx, "IdP tenant deleted successfully",
		slog.String("tenant", tenantName),
	)
	return nil
}
