package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	ct "github.com/launchdarkly/go-configtypes"
	"github.com/launchdarkly/go-sdk-common/v3/ldlog"
)

var (
	errTLSEnabledWithoutCertOrKey      = errors.New("TLS cert and key are required if TLS is enabled")
	errAutoConfPropertiesWithNoKey     = errors.New("must specify auto-configuration key if other auto-configuration properties are set")
	errAutoConfWithEnvironments        = errors.New("cannot configure specific environments if auto-configuration is enabled")
	errFileDataWithAutoConf            = errors.New("cannot specify both auto-configuration key and file data source")
	errOfflineModePropertiesWithNoFile = errors.New("must specify offline mode filename if other offline mode properties are set")
	errOfflineModeWithEnvironments     = errors.New("cannot configure specific environments if offline mode is enabled")
	errMaxInboundPayloadSize           = errors.New("max inbound payload size must be greater than zero")
	errMaxClientRequestBodySize        = errors.New("max client request body size must be greater than zero")
	errRedisConnectTimeout             = errors.New("connect timeout for Redis must be greater than zero")
	errRedisReadTimeout                = errors.New("read timeout for Redis must be greater than zero")
	errAutoConfWithoutDBDisambig       = errors.New(`when using auto-configuration with database storage, database prefix (or,` +
		` if using DynamoDB, table name) must be specified and must contain "` + AutoConfigEnvironmentIDPlaceholder + `"`)
	errRedisURLWithHostAndPort         = errors.New("please specify Redis URL or host/port, but not both")
	errRedisBadHostname                = errors.New("invalid Redis hostname")
	errConsulTokenAndTokenFile         = errors.New("Consul token must be specified as either an inline value or a file, but not both") //nolint:staticcheck
	errAutoConfWithFilters             = errors.New("cannot configure filters if auto-configuration is enabled")
	errCacheKeyWithoutStore            = errors.New("AUTO_CONFIG_CACHE_KEY requires Redis or DynamoDB to be enabled")
	errCacheKeyWithoutDynamoTable      = errors.New("AUTO_CONFIG_CACHE_KEY with DynamoDB requires DYNAMODB_TABLE to be set")
	errMissingProjKey                  = errors.New("when filters are configured, all environments must specify a 'projKey'")
	errReadOnlyStoreWithFiniteCacheTTL = errors.New("a read-only database requires an infinite cache TTL:" +
		" set CACHE_TTL (localTtl) to a negative value")
	errReadOnlyNotOnConfiguredDatabase = errors.New("readOnly is set for a database that is not configured:" +
		" set readOnly in the section of the database that Relay uses")
	errInvalidFileDataSourceMonitoringInterval = fmt.Errorf("file data source monitoring interval must be >= %s", minimumFileDataSourceMonitoringInterval)
	errInvalidCredentialCleanupInterval        = fmt.Errorf("expired credential cleanup interval must be >= %s", minimumCredentialCleanupInterval)
)

const warnMetricsCapacityBelowMinimum = "configured usage metrics event capacity of %d is below the minimum of %d; using %[2]d instead"

func errEnvironmentWithNoSDKKey(envName string) error {
	return fmt.Errorf("SDK key is required for environment %q", envName)
}

func errMultipleDatabases(databases []string) error {
	return fmt.Errorf("multiple databases are enabled (%s); only one is allowed", strings.Join(databases, ", "))
}

func errEnvWithoutDBDisambiguation(envName string, canUseTableName bool) error {
	if canUseTableName {
		return fmt.Errorf("environment %q does not have a prefix or table name specified for database storage", envName)
	}
	return fmt.Errorf("environment %q does not have a prefix specified for database storage", envName)
}

func errEnvsShareDBNamespace(envName1, envName2 string, ns dbNamespace, isDynamoDB bool) error {
	if isDynamoDB {
		prefix := fmt.Sprintf("prefix %q", ns.prefix)
		if ns.prefix == "" {
			prefix = "no prefix"
		}
		return fmt.Errorf("environments %q and %q both use DynamoDB table %q with %s; each environment must"+
			" have a different prefix or table name", envName1, envName2, ns.tableName, prefix)
	}
	return fmt.Errorf("environments %q and %q both use database prefix %q; each environment must have a"+
		" different prefix", envName1, envName2, ns.prefix)
}

func errFilterUnknownProject(projKey string) error {
	return fmt.Errorf("filters are configured for project '%s', but no environment references that project", projKey)
}

func errFilterEmptyKeys(projKey string) error {
	return fmt.Errorf("filter key list for project '%s' cannot be empty", projKey)
}

func errFilterInvalidKey(projKey string, i int) error {
	return fmt.Errorf("filter key [%d] for project '%s' is malformed (note: lists are comma-delimited)", i, projKey)
}

func warnEnvWithoutDBDisambiguation(envName string, canUseTableName bool) string {
	return errEnvWithoutDBDisambiguation(envName, canUseTableName).Error() +
		"; this would be an error if multiple environments were configured"
}

// ValidateConfig ensures that the configuration does not contain contradictory properties.
//
// This method covers validation rules that can't be enforced on a per-field basis (for instance, if
// either field A or field B can be specified but it's invalid to specify both). It is allowed to modify
// the Config struct in order to canonicalize settings in a way that simplifies things for the Relay code
// (for instance, converting Redis host/port settings into a Redis URL, or converting deprecated fields to
// non-deprecated ones).
//
// LoadConfigFromEnvironment and LoadConfigFromFile both call this method as a last step, but it is also
// called again by the Relay constructor because it is possible for application code that uses Relay as a
// library to construct a Config programmatically.
func ValidateConfig(c *Config, loggers ldlog.Loggers) error {
	var result ct.ValidationResult

	validateConfigDefaultURLs(c)
	validateConfigTLS(&result, c)
	validateConfigEnvironments(&result, c)
	validateConfigDatabases(&result, c, loggers)
	validateConfigFilters(&result, c)
	validateAutoConfigCache(&result, c)
	validateOfflineMode(&result, c)
	validateCredentialCleanupInterval(&result, c)
	validateMaxInboundPayloadSize(&result, c)
	validateMaxClientRequestBodySize(&result, c)
	validateMetricsCapacity(c, loggers)

	return result.GetError()
}

func validateConfigDefaultURLs(c *Config) {
	switch {
	case !c.Main.BaseURI.IsDefined(),
		*c.Main.BaseURI.Get() == *defaultBaseURI.Get(),
		*c.Main.BaseURI.Get() == *oldDefaultBaseURI.Get():
		c.Main.BaseURI = defaultBaseURI
		if !c.Main.ClientSideBaseURI.IsDefined() {
			c.Main.ClientSideBaseURI = defaultClientSideBaseURI
		}
	default:
		// BaseuRI was set to some custom value, which may mean the customer has a private
		// instance. In that case, the default for ClientSideBaseURI if not specified should be to
		// make it the same as BaseURI.
		if !c.Main.ClientSideBaseURI.IsDefined() {
			c.Main.ClientSideBaseURI = c.Main.BaseURI
		}
	}
	if !c.Main.StreamURI.IsDefined() {
		c.Main.StreamURI = defaultStreamURI
	}
	if !c.Events.EventsURI.IsDefined() {
		c.Events.EventsURI = defaultEventsURI
	}
}

func validateConfigTLS(result *ct.ValidationResult, c *Config) {
	if c.Main.TLSEnabled && (c.Main.TLSCert == "" || c.Main.TLSKey == "") {
		result.AddError(nil, errTLSEnabledWithoutCertOrKey)
	}
}

func validateConfigEnvironments(result *ct.ValidationResult, c *Config) {
	if c.AutoConfig.Key == "" {
		if c.AutoConfig.EnvDatastorePrefix != "" || c.AutoConfig.EnvDatastoreTableName != "" ||
			len(c.AutoConfig.EnvAllowedOrigin.Values()) != 0 || len(c.AutoConfig.EnvAllowedHeader.Values()) != 0 {
			result.AddError(nil, errAutoConfPropertiesWithNoKey)
		}
	} else if len(c.Environment) != 0 {
		result.AddError(nil, errAutoConfWithEnvironments)
	}
	if c.OfflineMode.FileDataSource == "" {
		if c.OfflineMode.EnvDatastorePrefix != "" || c.OfflineMode.EnvDatastoreTableName != "" ||
			len(c.OfflineMode.EnvAllowedOrigin.Values()) != 0 || len(c.OfflineMode.EnvAllowedHeader.Values()) != 0 || c.OfflineMode.FileDataSourceMonitoringInterval.IsDefined() {
			result.AddError(nil, errOfflineModePropertiesWithNoFile)
		}
	} else {
		if c.AutoConfig.Key != "" {
			result.AddError(nil, errFileDataWithAutoConf)
		}
		if len(c.Environment) != 0 {
			result.AddError(nil, errOfflineModeWithEnvironments)
		}
	}

	for envName, envConfig := range c.Environment {
		if envConfig.SDKKey == "" {
			result.AddError(nil, errEnvironmentWithNoSDKKey(envName))
		}
	}
}

func validateConfigFilters(result *ct.ValidationResult, c *Config) {
	if len(c.Filters) == 0 {
		return
	}
	// If Auto Config is enabled, then filters will have no effect and should cause an error.
	if c.AutoConfig.Key != "" {
		result.AddError(nil, errAutoConfWithFilters)
		return
	}
	for _, proj := range c.Environment {
		if proj.ProjKey == "" {
			result.AddError(nil, errMissingProjKey)
			return
		}
	}
	for projKey, conf := range c.Filters {
		// For every project key defined by a [filter] section,
		// that project key must be referenced by at least one environment.
		foundProj := false
		for _, e := range c.Environment {
			if e.ProjKey == projKey {
				foundProj = true
				break
			}
		}
		if !foundProj {
			result.AddError(nil, errFilterUnknownProject(projKey))
			continue
		}

		// The list of filter keys cannot be empty
		if len(conf.Keys.Values()) == 0 {
			result.AddError(nil, errFilterEmptyKeys(projKey))
		} else {
			// Filter keys cannot be empty strings
			for i, k := range conf.Keys.Values() {
				if k == "" {
					result.AddError(nil, errFilterInvalidKey(projKey, i))
				}
			}
		}
	}
}

func validateAutoConfigCache(result *ct.ValidationResult, c *Config) {
	if !c.AutoConfig.Key.Defined() || strings.TrimSpace(c.AutoConfig.CacheKey) == "" {
		return
	}
	hasStore := c.Redis.URL.IsDefined() || c.DynamoDB.Enabled
	if !hasStore {
		result.AddError(nil, errCacheKeyWithoutStore)
	}
	if c.DynamoDB.Enabled && strings.TrimSpace(c.DynamoDB.TableName) == "" {
		result.AddError(nil, errCacheKeyWithoutDynamoTable)
	}
}

func validateOfflineMode(result *ct.ValidationResult, c *Config) {
	if c.OfflineMode.FileDataSourceMonitoringInterval.IsDefined() {
		interval := c.OfflineMode.FileDataSourceMonitoringInterval.GetOrElse(0)
		if interval < minimumFileDataSourceMonitoringInterval {
			result.AddError(nil, errInvalidFileDataSourceMonitoringInterval)
		}
	}
}

func validateCredentialCleanupInterval(result *ct.ValidationResult, c *Config) {
	if c.Main.ExpiredCredentialCleanupInterval.IsDefined() {
		interval := c.Main.ExpiredCredentialCleanupInterval.GetOrElse(0)
		if interval < minimumCredentialCleanupInterval {
			result.AddError(nil, errInvalidCredentialCleanupInterval)
		}
	}
}

func validateMaxInboundPayloadSize(result *ct.ValidationResult, c *Config) {
	if c.Events.MaxInboundPayloadSize.IsDefined() {
		size := c.Events.MaxInboundPayloadSize.GetOrElse(0)
		if size <= 0 {
			result.AddError(nil, errMaxInboundPayloadSize)
		}
	}
}

func validateMaxClientRequestBodySize(result *ct.ValidationResult, c *Config) {
	if c.Main.MaxClientRequestBodySize.IsDefined() {
		size := c.Main.MaxClientRequestBodySize.GetOrElse(0)
		if size <= 0 {
			result.AddError(nil, errMaxClientRequestBodySize)
		}
	}
}

// validateMetricsCapacity enforces the minimum queue capacity for the usage-metrics event publisher.
// Rather than fail startup on a too-small value, it clamps the value up to the minimum and warns.
func validateMetricsCapacity(c *Config, loggers ldlog.Loggers) {
	if !c.Events.MetricsCapacity.IsDefined() {
		return
	}
	if c.Events.MetricsCapacity.GetOrElse(0) < minimumMetricsCapacity {
		loggers.Warnf(warnMetricsCapacityBelowMinimum, c.Events.MetricsCapacity.GetOrElse(0), minimumMetricsCapacity)
		// This value is a constant known to be greater than zero, so the constructor cannot fail.
		clamped, _ := ct.NewOptIntGreaterThanZero(minimumMetricsCapacity)
		c.Events.MetricsCapacity = clamped
	}
}

func validateConfigDatabases(result *ct.ValidationResult, c *Config, loggers ldlog.Loggers) {
	normalizeRedisConfig(result, c)
	validateRedisTimeouts(result, c)

	databases := []string{}
	if c.Redis.URL.IsDefined() {
		databases = append(databases, "Redis")
	}
	if c.Consul.Host != "" {
		databases = append(databases, "Consul")
	}
	if c.DynamoDB.Enabled {
		databases = append(databases, "DynamoDB")
	}

	if len(databases) == 0 {
		return
	}
	if len(databases) > 1 {
		result.AddError(nil, errMultipleDatabases(databases))
		return // no point doing further database config validation if it's in this state
	}

	// A configuration file can set readOnly in a section of a database that Relay does not use. Then
	// Relay would write to the database that it uses.
	if !c.IsPersistentStoreReadOnly() && (c.Redis.ReadOnly || c.Consul.ReadOnly || c.DynamoDB.ReadOnly) {
		result.AddError(nil, errReadOnlyNotOnConfiguredDatabase)
	}
	// A read-only Relay with a finite cache TTL can read old data from the replica when the cache
	// expires, and keep it for the full TTL. With an infinite TTL, Relay reads the replica only
	// before it gets data from LaunchDarkly.
	if c.IsPersistentStoreReadOnly() && c.persistentStoreCacheTTL().GetOrElse(DefaultDatabaseCacheTTL) >= 0 {
		result.AddError(nil, errReadOnlyStoreWithFiniteCacheTTL)
	}

	if c.Consul.Host != "" {
		if c.Consul.Token != "" && c.Consul.TokenFile != "" {
			result.AddError(nil, errConsulTokenAndTokenFile)
		}
	}

	// When using a database, if there is more than one environment configured, they must be distinguished by
	// different prefixes (or, when using DynamoDB, you can use different table names). In auto-config mode,
	// we must assume that there are multiple environments.
	switch {
	case len(c.Environment) == 1:
		for name, e := range c.Environment {
			if e.Prefix == "" && (!c.DynamoDB.Enabled || e.TableName == "") {
				loggers.Warn(warnEnvWithoutDBDisambiguation(name, c.DynamoDB.Enabled))
			}
		}

	case len(c.Environment) > 1:
		for name, e := range c.Environment {
			if e.Prefix == "" && (!c.DynamoDB.Enabled || e.TableName == "") {
				result.AddError(nil, errEnvWithoutDBDisambiguation(name, c.DynamoDB.Enabled))
			}
		}
		validateDistinctDBNamespaces(result, c)

	case c.AutoConfig.Key.Defined():
		// Same as previous case, except that in auto-config mode we must assume that there are multiple environments.
		if !strings.Contains(c.AutoConfig.EnvDatastorePrefix, AutoConfigEnvironmentIDPlaceholder) &&
			(!c.DynamoDB.Enabled || !strings.Contains(c.AutoConfig.EnvDatastoreTableName, AutoConfigEnvironmentIDPlaceholder)) {
			result.AddError(nil, errAutoConfWithoutDBDisambig)
		}
	}
}

// dbNamespace identifies the set of database keys an environment reads and writes. tableName is only
// used for DynamoDB.
type dbNamespace struct {
	tableName string
	prefix    string
}

// validateDistinctDBNamespaces reports an error for each pair of environments that would share database
// keys. Environments that share keys overwrite each other's flag data and Big Segment sync state.
//
// Environments with no prefix (and, for DynamoDB, no table name of their own) are skipped, because they
// already fail validation with errEnvWithoutDBDisambiguation.
func validateDistinctDBNamespaces(result *ct.ValidationResult, c *Config) {
	// Sort the names so that the error names the same two environments on every run.
	names := make([]string, 0, len(c.Environment))
	for name := range c.Environment {
		names = append(names, name)
	}
	slices.Sort(names)

	owners := make(map[dbNamespace]string, len(names))
	for _, name := range names {
		e := c.Environment[name]
		if e.Prefix == "" && (!c.DynamoDB.Enabled || e.TableName == "") {
			continue
		}
		// This mirrors sdks.GetDynamoDBBasicProperties. For Redis and Consul there is one database for all
		// environments, so the prefix alone identifies the namespace. A non-empty prefix is used as-is by
		// every store, so the stores' default prefixes don't come into play here.
		ns := dbNamespace{prefix: e.Prefix}
		if c.DynamoDB.Enabled {
			ns.tableName = e.TableName
			if ns.tableName == "" {
				ns.tableName = c.DynamoDB.TableName
			}
		}
		if owner, ok := owners[ns]; ok {
			result.AddError(nil, errEnvsShareDBNamespace(owner, name, ns, c.DynamoDB.Enabled))
			continue
		}
		owners[ns] = name
	}
}

func validateRedisTimeouts(result *ct.ValidationResult, c *Config) {
	if c.Redis.ConnectTimeout.IsDefined() && c.Redis.ConnectTimeout.GetOrElse(0) <= 0 {
		result.AddError(nil, errRedisConnectTimeout)
	}
	if c.Redis.ReadTimeout.IsDefined() && c.Redis.ReadTimeout.GetOrElse(0) <= 0 {
		result.AddError(nil, errRedisReadTimeout)
	}
}

func normalizeRedisConfig(result *ct.ValidationResult, c *Config) {
	if c.Redis.URL.IsDefined() {
		if c.Redis.Host != "" || c.Redis.Port.IsDefined() {
			result.AddError(nil, errRedisURLWithHostAndPort)
		}
	} else if c.Redis.Host != "" || c.Redis.Port.IsDefined() {
		host := c.Redis.Host
		if host == "" {
			host = defaultRedisHost
		}
		port := c.Redis.Port.GetOrElse(defaultRedisPort)
		url, err := ct.NewOptURLAbsoluteFromString(fmt.Sprintf("redis://%s:%d", host, port))
		if err != nil {
			result.AddError(nil, errRedisBadHostname)
		}
		c.Redis.URL = url
		c.Redis.Host = ""
		c.Redis.Port = ct.OptIntGreaterThanZero{}
	}
}
