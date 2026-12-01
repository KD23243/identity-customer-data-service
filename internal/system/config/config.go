/*
 * Copyright (c) (2025-2026), Choreo Labs LLC. (https://choreolabs.com).
 *
 * Choreo Labs licenses this file to you under the Apache License,
 * Version 2.0 (the "License"); you may not use this file except
 * in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

// Package config defines the CDS configuration and holds the configuration of the running server.
package config

import (
	"net"
	"strconv"
)

// AddrConfig is the address the server listens on.
type AddrConfig struct {
	Port int    `yaml:"port"`
	Host string `yaml:"host"`
}

// LogConfig configures the three log types of CDS: the application log (app), the access log
// (access), and the audit log (audit). Each log type has two outputs: console and file.
//
// The keys of an output come from the block of the log type, then from log.outputs, then from the
// built-in default. With no log block, all log types write text records to the console.
type LogConfig struct {
	// LogLevel is the minimum level of the application log. App.Level takes precedence. This key
	// stays valid, so that existing deployment files keep working.
	LogLevel string `yaml:"log_level"`
	// Outputs holds the default output keys for all log types.
	Outputs LogOutputsConfig `yaml:"outputs"`
	// App configures the application log.
	App AppLogConfig `yaml:"app"`
	// Access configures the access log.
	Access AccessLogConfig `yaml:"access"`
	// Audit configures the audit log.
	Audit AuditLogConfig `yaml:"audit"`
}

// LogOutputsConfig holds the outputs of a log type, or the defaults for all log types.
type LogOutputsConfig struct {
	// Console writes the records to standard output.
	Console LogConsoleConfig `yaml:"console"`
	// File writes the records to a rotating file.
	File LogFileConfig `yaml:"file"`
}

// LogConsoleConfig configures the console output.
type LogConsoleConfig struct {
	// Enabled turns the output on. The default is true.
	Enabled *bool `yaml:"enabled"`
	// Format is the record format: "text" or "json". The default is "text".
	Format string `yaml:"format"`
}

// LogFileConfig configures the file output.
type LogFileConfig struct {
	// Enabled turns the output on. The default is false.
	Enabled *bool `yaml:"enabled"`
	// Format is the record format: "text" or "json". The default is "json".
	Format string `yaml:"format"`
	// Name is the name of the file. It is valid only in the block of a log type. The defaults are
	// cdd.log, http_access.log, and audit.log.
	Name string `yaml:"name"`
	// Dir is the directory of the file, relative to CDS_HOME unless absolute. The default is
	// repository/logs.
	Dir string `yaml:"dir"`
	// MaxSizeMB is the size at which the file rotates. The file also rotates each day. The default
	// is 10.
	MaxSizeMB int `yaml:"max_size_mb"`
	// MaxBackups is the number of rotated files to keep. The default is 20.
	MaxBackups int `yaml:"max_backups"`
}

// AppLogConfig configures the application log.
type AppLogConfig struct {
	// Level is the minimum level: DEBUG, INFO, WARN, or ERROR. The default is INFO.
	Level string `yaml:"level"`
	// Outputs overrides the default outputs.
	Outputs LogOutputsConfig `yaml:"outputs"`
}

// AccessLogConfig configures the access log.
type AccessLogConfig struct {
	// Enabled turns the access log on. The default is true.
	Enabled *bool `yaml:"enabled"`
	// Outputs overrides the default outputs.
	Outputs LogOutputsConfig `yaml:"outputs"`
}

// AuditLogConfig configures the audit log. Its records are always JSON.
type AuditLogConfig struct {
	// Enabled turns the audit log on. The default is true.
	Enabled *bool `yaml:"enabled"`
	// Outputs overrides the default outputs. A format other than "json" is refused.
	Outputs LogOutputsConfig `yaml:"outputs"`
}

// AuthConfig holds the settings for cross-origin requests.
type AuthConfig struct {
	CORSAllowedOrigins []string `yaml:"cors_allowed_origins"`
}

// AuthServerConfig holds the identity server endpoints and credentials CDS uses, and the scopes each
// operation requires.
type AuthServerConfig struct {
	Host                      string              `yaml:"host"`
	Port                      string              `yaml:"port"`
	ADUISHostname             string              `yaml:"adu_is_hostname"`
	CookieDomain              string              `yaml:"cookieDomain"`
	IntrospectionEndPoint     string              `yaml:"introspectionEndpoint"`
	TokenEndpoint             string              `yaml:"tokenEndpoint"`
	JWKSEndpoint              string              `yaml:"jwksEndpoint"` // Default: /oauth2/jwks
	ClientID                  string              `yaml:"client_id"`
	ClientSecret              string              `yaml:"client_secret"`
	IntrospectionClientID     string              `yaml:"introspection_client_id"`
	IntrospectionClientSecret string              `yaml:"introspection_client_secret"`
	AdminUsername             string              `yaml:"admin_username"`
	AdminPassword             string              `yaml:"admin_password"`
	RequiredScopes            map[string][]string `yaml:"required_scopes"`
	IsSystemAppGrantEnabled   bool                `yaml:"isSystemAppGrantEnabled"`
}

// SQLiteConfig holds the settings for the inbuilt datasource. A numeric field
// of zero, which is also what an omitted field gives, means "use the
// application default". A negative value is refused at start.
type SQLiteConfig struct {
	// Path is the database file location, relative to CDS_HOME unless
	// absolute.
	Path string `yaml:"path"`
	// Options is the DSN query string appended to Path. Setting it replaces
	// the defaults, so include every option that is needed.
	Options string `yaml:"options"`
	// MaxOpenConns bounds the connection pool.
	MaxOpenConns int `yaml:"max_open_conns"`
}

// PostgresConfig holds the connection pool settings for PostgreSQL. The values
// are per instance, because one instance holds one pool. A field of zero,
// which is also what an omitted field gives, means "use the application
// default". A negative value is refused at start.
type PostgresConfig struct {
	// MaxOpenConns bounds the connections the pool holds, in use and idle
	// together.
	MaxOpenConns int `yaml:"max_open_conns"`
	// MaxIdleConns is how many unused connections stay open. It may not be
	// above MaxOpenConns, and the server refuses to start when it is.
	MaxIdleConns int `yaml:"max_idle_conns"`
	// ConnMaxLifetimeSeconds retires a connection at this age, even a healthy
	// one, so that a failover or a DNS change takes effect.
	ConnMaxLifetimeSeconds int `yaml:"conn_max_lifetime_seconds"`
	// ConnMaxIdleTimeSeconds closes a connection that stays unused for this
	// long.
	ConnMaxIdleTimeSeconds int `yaml:"conn_max_idle_time_seconds"`
	// ConnectTimeoutSeconds bounds one connection attempt, from the TCP dial to
	// the end of the startup handshake. It also bounds the check that runs when
	// the pool opens, so a database that cannot be reached fails the server
	// start within a known time instead of waiting for the operating system.
	ConnectTimeoutSeconds int `yaml:"connect_timeout_seconds"`
}

// MySQLConfig holds the connection pool settings for MySQL. The fields mean the
// same as the fields of PostgresConfig, and zero takes the application default.
type MySQLConfig struct {
	MaxOpenConns           int `yaml:"max_open_conns"`
	MaxIdleConns           int `yaml:"max_idle_conns"`
	ConnMaxLifetimeSeconds int `yaml:"conn_max_lifetime_seconds"`
	ConnMaxIdleTimeSeconds int `yaml:"conn_max_idle_time_seconds"`
	ConnectTimeoutSeconds  int `yaml:"connect_timeout_seconds"`
}

// MSSQLConfig holds the connection pool settings for Microsoft SQL Server. The
// fields mean the same as the fields of PostgresConfig, and zero takes the
// application default.
type MSSQLConfig struct {
	MaxOpenConns           int `yaml:"max_open_conns"`
	MaxIdleConns           int `yaml:"max_idle_conns"`
	ConnMaxLifetimeSeconds int `yaml:"conn_max_lifetime_seconds"`
	ConnMaxIdleTimeSeconds int `yaml:"conn_max_idle_time_seconds"`
	ConnectTimeoutSeconds  int `yaml:"connect_timeout_seconds"`
}

// OracleConfig holds the connection pool settings for Oracle Database.
type OracleConfig struct {
	MaxOpenConns           int `yaml:"max_open_conns"`
	MaxIdleConns           int `yaml:"max_idle_conns"`
	ConnMaxLifetimeSeconds int `yaml:"conn_max_lifetime_seconds"`
	ConnMaxIdleTimeSeconds int `yaml:"conn_max_idle_time_seconds"`
	ConnectTimeoutSeconds  int `yaml:"connect_timeout_seconds"`
}

// DataSourceConfig selects and configures the database.
type DataSourceConfig struct {
	Type string `yaml:"type"` // "sqlite" (inbuilt, the default), "postgres", "mysql", "mssql" or "oracle"

	Hostname string `yaml:"hostname"`
	Port     int    `yaml:"port"`
	Name     string `yaml:"name"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	SSLMode  string `yaml:"sslmode"`

	// PostgreSQL connection pool settings. Read only when Type is "postgres".
	Postgres PostgresConfig `yaml:"postgres"`

	// MySQL connection pool settings. Read only when Type is "mysql".
	MySQL MySQLConfig `yaml:"mysql"`

	// MSSQL connection pool settings. Read only when Type is "mssql".
	MSSQL MSSQLConfig `yaml:"mssql"`

	// Oracle connection pool settings. Read only when Type is "oracle".
	Oracle OracleConfig `yaml:"oracle"`

	// SQLite settings. Read only when Type is "sqlite".
	SQLite SQLiteConfig `yaml:"sqlite"`
}

// ExternalBrokerConfig holds the connection settings that are common to
// broker-backed queue providers (e.g. any STOMP-compatible broker such as
// ActiveMQ or Artemis). Providers that need additional broker-specific
// settings should be configured via environment variables or a dedicated
// sub-section added to this struct.
type ExternalBrokerConfig struct {
	// Addr is the broker address in "host:port" format (e.g. "localhost:61613").
	Addr string `yaml:"addr"`
	// Username is the broker login name.
	Username string `yaml:"username"`
	// Password is the broker passcode.
	Password string `yaml:"password"`
	// ProfileQueueName is the destination used for profile unification
	// messages (e.g. "/queue/cds-profile-unification").
	ProfileQueueName string `yaml:"profile_queue_name"`
	// SchemaSyncQueueName is the destination used for schema sync
	// messages (e.g. "/queue/cds-schema-sync").
	SchemaSyncQueueName string `yaml:"schema_sync_queue_name"`
}

// MessageQueueConfig selects the queue provider and its settings. When Type
// is empty or "memory" the built-in in-memory queue is used. Set Type to the
// name of any registered provider (e.g. "activemq") to use an external broker.
// See docs/extending-queue-providers.md for how to add a custom provider.
type MessageQueueConfig struct {
	// Type is the queue provider to use: "memory" (default) or the name of
	// any registered external provider (e.g. "activemq").
	Type   string               `yaml:"type"`
	Broker ExternalBrokerConfig `yaml:"broker"`
}

// Application identifier types.
const (
	ApplicationIdentifierTypeClientID = "client_id"
	ApplicationIdentifierTypeAppID    = "app_id"
)

// Config is the server configuration read from the deployment file.
type Config struct {
	Addr         AddrConfig         `yaml:"addr"`
	Sync         SyncConfig         `yaml:"sync"`
	ServerURL    string             `yaml:"server_url"`
	Log          LogConfig          `yaml:"log"`
	Auth         AuthConfig         `yaml:"auth"`
	AuthServer   AuthServerConfig   `yaml:"auth_server"`
	IDP          IDPConfig          `yaml:"idp"`
	DataSource   DataSourceConfig   `yaml:"datasource"`
	TLS          TLSConfig          `yaml:"tls"`
	Cleanup      CleanupConfig      `yaml:"cleanup"`
	MessageQueue MessageQueueConfig `yaml:"message_queue"`
	Shutdown     ShutdownConfig     `yaml:"shutdown"`
	// ApplicationIdentifierType selects how applications are identified: "app_id", as the shipped
	// configuration sets it, or "client_id", which is also what an unset value means.
	ApplicationIdentifierType string `yaml:"application_identifier_type"`
	// OrganizationManagement enables the organization tree, sub organization paths, and sharing.
	OrganizationManagement OrganizationManagementConfig `yaml:"organization_management"`

	IdentityResolution IdentityResolutionConfig `yaml:"identity_resolution"`
}

// IDPConfig selects the identity provider of the deployment.
type IDPConfig struct {
	// Type is "wso2is", the default when it is empty.
	Type string `yaml:"type"`
	// ServiceCredentials governs the credentials CDS calls the identity
	// provider with, which the identity provider sends per organization.
	ServiceCredentials ServiceCredentialsConfig `yaml:"service_credentials"`
}

// ServiceCredentialsConfig governs the service-to-service credentials CDS calls
// the identity provider's management APIs with, one pair per organization.
//
// auth_server.client_id/client_secret belong to one tenant and can only
// authenticate at that tenant's token endpoint. Where CDS serves more than one
// organization, the identity provider sends a pair for each organization as it
// enables CDS, to POST /service-credentials/sync (WSO2 Identity Server creates
// an application per organization for it). CDS keeps them in its database and
// uses them in place of the configured pair.
type ServiceCredentialsConfig struct {
	// EncryptionKey seals the client secrets at rest: 32 bytes, base64
	// encoded, as `openssl rand -base64 32` prints. Leaving it empty turns the
	// feature off: CDS stores no credentials and uses the configured pair for
	// every organization. A key that is set but not usable stops the server.
	//
	// Only an identity provider whose adapter verifies service credentials
	// sends them, which today is wso2is. A key with any other identity
	// provider stops the server.
	//
	// The secret cannot be hashed instead. CDS presents it to the token
	// endpoint on every token request, and a hash cannot be presented.
	EncryptionKey string `yaml:"encryption_key"`

	// IntrospectionAuth is how CDS uses the service credentials at the
	// introspection endpoint: "bearer_token" (default) sends a token with the
	// scope internal_oauth2_introspect; "client_secret_basic" sends the client
	// ID and secret with HTTP Basic auth. The configured introspection client is
	// not affected.
	IntrospectionAuth string `yaml:"introspection_auth"`
}

// The values of idp.service_credentials.introspection_auth.
const (
	IntrospectionAuthBearerToken       = "bearer_token"
	IntrospectionAuthClientSecretBasic = "client_secret_basic"
)

// OrganizationManagementConfig enables organization management. The organization tables must exist
// before it is enabled.
type OrganizationManagementConfig struct {
	// Enabled is false by default.
	Enabled bool `yaml:"enabled"`
}

// IdentityResolutionConfig holds server-wide settings for profile matching.
type IdentityResolutionConfig struct {
	// AllowEvidenceStrengthOverride lets a unification rule carry its own match_strength
	// and mismatch_strength instead of taking the values derived from its attribute_type.
	//
	// Off by default. The strengths decide whether an attribute can merge two profiles on
	// its own and whether a difference in it blocks a merge outright, so getting them wrong
	// silently changes who gets merged. Until there is a way for an operator to see the
	// effect of a change before committing to it, the derived values are the safer contract
	// and the fields are rejected rather than quietly ignored.
	AllowEvidenceStrengthOverride bool `yaml:"allow_evidence_strength_override"`

	// FuzzyMatchingEnabled switches tolerant matching on for the whole server.
	//
	// Off when the key is absent, so a deployment.yaml written before the key existed keeps
	// matching exactly as it did after an upgrade, rather than finding that an upgrade
	// changed which profiles get unified. The shipped deployment.yaml sets it to true, so a new
	// deployment has tolerant matching available from the start.
	//
	// While off, new fuzzy rules are refused, the options endpoint stops offering the
	// method, and a rule already stored as fuzzy is evaluated as an exact match. Switching
	// it back on restores that rule, because only the reading of it changes.
	//
	// Turning it off undoes nothing: profiles already unified stay unified, review tasks a
	// fuzzy rule raised stay in the queue to be answered, and blocking keys written for
	// fuzzy matching remain until each profile is next re-indexed.
	FuzzyMatchingEnabled bool `yaml:"fuzzy_matching_enabled"`

	// UnificationWorkers is how many queued profiles one instance unifies at the same time.
	// Zero, which is also what an omitted key gives, means constants.DefaultUnificationWorkers, or
	// constants.DefaultSQLiteUnificationWorkers on SQLite.
	// A negative value is refused at start.
	UnificationWorkers int `yaml:"unification_workers"`
}

// ShutdownConfig bounds the graceful shutdown of the whole process. Zero, which
// is also what an omitted field gives, means "use the application default". A
// negative value is refused at start.
type ShutdownConfig struct {
	GracePeriodSeconds int `yaml:"grace_period_seconds"`
}

// UsesAppIDIdentifier reports whether applications are identified by the app ID.
func (c Config) UsesAppIDIdentifier() bool {
	return c.ApplicationIdentifierType == ApplicationIdentifierTypeAppID
}

// SyncConfig places the sync endpoints, the ones only the identity server calls, on a listener of
// their own, which is never exposed with the public APIs.
type SyncConfig struct {
	// Addr is the address of the sync listener, on the host of Addr when it names none. Without a port,
	// or with the address of Addr, the sync endpoints are served on Addr, beside the public APIs.
	Addr AddrConfig `yaml:"addr"`
	// RequireClientCert makes the sync listener require, in the TLS handshake, a client certificate that
	// ClientTrustStore verifies. It needs a sync listener of its own: the public listener never asks
	// for a client certificate, so browsers and SDKs are never affected.
	RequireClientCert bool `yaml:"require_client_cert"`
	// ClientTrustStore holds the client certificates the sync listener accepts: the identity server's
	// own, or a CA that issues only to it. Never the system CAs.
	ClientTrustStore string `yaml:"client_trust_store"`
	// ServerCert and ServerKey are the key pair the sync listener presents, for the internal name the
	// identity server reaches it on. Unset, it presents tls.server_cert and tls.server_key.
	ServerCert string `yaml:"server_cert"`
	ServerKey  string `yaml:"server_key"`
}

// SyncSeparate reports whether the sync endpoints have a listener of their own: sync.addr names a port,
// and an address other than addr.
func (c Config) SyncSeparate() bool {
	if c.Sync.Addr.Port == 0 {
		return false
	}
	return c.syncHost() != c.Addr.Host || c.Sync.Addr.Port != c.Addr.Port
}

// SyncAddress is the address of the sync listener: sync.addr, on the host of addr when it names none.
func (c Config) SyncAddress() string {
	return net.JoinHostPort(c.syncHost(), strconv.Itoa(c.Sync.Addr.Port))
}

func (c Config) syncHost() string {
	if c.Sync.Addr.Host == "" {
		return c.Addr.Host
	}
	return c.Sync.Addr.Host
}

// TLSConfig holds the certificates of the server and whether mutual TLS is on.
type TLSConfig struct {
	MTLSEnabled             bool   `yaml:"mtls_enabled"`
	CertDir                 string `yaml:"cert_dir"`
	CDSPublicCert           string `yaml:"server_cert"`
	CDSPrivateKey           string `yaml:"server_key"`
	IdentityServerPublicKey string `yaml:"client_cert"`
	TrustStore              string `yaml:"trust_store"`
}

// CleanupConfig holds the settings of the background cleanup jobs.
type CleanupConfig struct {
	Cookie CookieCleanupConfig `yaml:"cookie"`
}

// CookieCleanupConfig controls the job that deletes inactive cookies. Interval is in seconds.
type CookieCleanupConfig struct {
	Enabled   bool `yaml:"enabled"`
	Interval  int  `yaml:"interval"` // in seconds
	BatchSize int  `yaml:"batch_size"`
}
