package config

type testDataInvalidConfig struct {
	name         string
	envVarsError string
	fileError    string
	envVars      map[string]string
	fileContent  string
}

func makeInvalidConfigs() []testDataInvalidConfig {
	return []testDataInvalidConfig{
		makeInvalidConfigMissingSDKKey(),
		makeInvalidConfigCredentialCleanupInterval("0s"),
		makeInvalidConfigCredentialCleanupInterval("-1s"),
		makeInvalidConfigCredentialCleanupInterval("99ms"),
		makeInvalidConfigTLSWithNoCertOrKey(),
		makeInvalidConfigTLSWithNoCert(),
		makeInvalidConfigTLSWithNoKey(),
		makeInvalidConfigTLSVersion(),
		makeInvalidConfigAutoConfKeyWithEnvironments(),
		makeInvalidConfigAutoConfAllowedOriginWithNoKey(),
		makeInvalidConfigAutoConfAllowedHeaderWithNoKey(),
		makeInvalidConfigAutoConfPrefixWithNoKey(),
		makeInvalidConfigAutoConfTableNameWithNoKey(),
		makeInvalidConfigFileDataWithAutoConfKey(),
		makeInvalidConfigFileDataWithEnvironments(),
		makeInvalidConfigOfflineModeAllowedOriginWithNoFile(),
		makeInvalidConfigOfflineModeAllowedHeaderWithNoFile(),
		makeInvalidConfigOfflineModePrefixWithNoFile(),
		makeInvalidConfigOfflineModeTableNameWithNoFile(),
		makeInvalidConfigOfflineModeWithMonitoringInterval("0s"),
		makeInvalidConfigOfflineModeWithMonitoringInterval("-1s"),
		makeInvalidConfigOfflineModeWithMonitoringInterval("99ms"),
		makeInvalidConfigRedisInvalidHostname(),
		makeInvalidConfigRedisInvalidDockerPort(),
		makeInvalidConfigRedisConflictingParams(),
		makeInvalidConfigRedisNoPrefix(),
		makeInvalidConfigRedisDuplicatePrefix(),
		makeInvalidConfigRedisAutoConfNoPrefix(),
		makeInvalidConfigConsulNoPrefix(),
		makeInvalidConfigConsulDuplicatePrefix(),
		makeInvalidConfigConsulAutoConfNoPrefix(),
		makeInvalidConfigConsulTokenAndTokenFile(),
		makeInvalidConfigDynamoDBNoPrefixOrTableName(),
		makeInvalidConfigDynamoDBDuplicatePrefixInGlobalTable(),
		makeInvalidConfigDynamoDBDuplicateTableNameWithoutPrefix(),
		makeInvalidConfigDynamoDBAutoConfNoPrefixOrTableName(),
		makeInvalidConfigMultipleDatabases(),
		makeInvalidConfigMaxClientRequestBodySize("0B"),
		makeInvalidConfigRedisTimeout("ConnectTimeout", "REDIS_CONNECT_TIMEOUT", errRedisConnectTimeout),
		makeInvalidConfigRedisTimeout("ReadTimeout", "REDIS_READ_TIMEOUT", errRedisReadTimeout),
		makeInvalidConfigReadOnlyStoreCacheTTL("Redis", "USE_REDIS", "Host = localhost", ""),
		makeInvalidConfigReadOnlyStoreCacheTTL("Redis", "USE_REDIS", "Host = localhost", "30s"),
		makeInvalidConfigReadOnlyStoreCacheTTL("Consul", "USE_CONSUL", "Host = localhost", "0s"),
		makeInvalidConfigReadOnlyStoreCacheTTL("DynamoDB", "USE_DYNAMODB", "Enabled = true\nTableName = t", "30s"),
		makeInvalidConfigReadOnlyOnOtherDatabase("Consul"),
		makeInvalidConfigReadOnlyOnOtherDatabase("DynamoDB"),
	}
}

// makeInvalidConfigReadOnlyOnOtherDatabase sets readOnly in a section that Relay does not use, while
// Relay uses Redis. Environment variables cannot do this, because STORE_READ_ONLY sets the section of
// each database that the environment variables configure.
func makeInvalidConfigReadOnlyOnOtherDatabase(section string) testDataInvalidConfig {
	c := testDataInvalidConfig{name: "read-only set for " + section + " while Redis is configured"}
	c.fileError = errReadOnlyNotOnConfiguredDatabase.Error()
	c.fileContent = "\n[Redis]\nHost = localhost\nLocalTTL = -1s\n\n[" + section + "]\nReadOnly = true\n"
	return c
}

func makeInvalidConfigReadOnlyStoreCacheTTL(section, useVar, fileSettings, cacheTTL string) testDataInvalidConfig {
	name := cacheTTL
	if name == "" {
		name = "default"
	}
	c := testDataInvalidConfig{name: section + " - read-only with cache TTL " + name}
	c.envVarsError = errReadOnlyStoreWithFiniteCacheTTL.Error()
	c.envVars = map[string]string{useVar: "1", "DYNAMODB_TABLE": "t", "STORE_READ_ONLY": "true"}
	c.fileContent = "\n[" + section + "]\n" + fileSettings + "\nReadOnly = true\n"
	if cacheTTL != "" {
		c.envVars["CACHE_TTL"] = cacheTTL
		c.fileContent += "LocalTTL = " + cacheTTL + "\n"
	}
	return c
}

func makeInvalidConfigRedisTimeout(fileKey, envVar string, err error) testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Redis " + fileKey + " of zero"}
	c.envVarsError = err.Error()
	c.envVars = map[string]string{"USE_REDIS": "1", envVar: "0s"}
	c.fileContent = `
[Redis]
Host = "localhost"
` + fileKey + ` = 0s
`
	return c
}

func makeInvalidConfigMaxClientRequestBodySize(size string) testDataInvalidConfig {
	c := testDataInvalidConfig{name: "max client request body size " + size}
	c.envVarsError = errMaxClientRequestBodySize.Error()
	c.envVars = map[string]string{"MAX_CLIENT_REQUEST_BODY_SIZE": size}
	c.fileContent = `
[Main]
MaxClientRequestBodySize = ` + size + `
`
	return c
}

func makeInvalidConfigMissingSDKKey() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "environment without SDK key"}
	c.fileContent = `
[Environment "envname"]
MobileKey = mob-xxx
`
	c.fileError = `SDK key is required for environment "envname"`
	return c
}

func makeInvalidConfigTLSWithNoCertOrKey() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "TLS without cert/key"}
	c.envVarsError = "TLS cert and key are required if TLS is enabled"
	c.envVars = map[string]string{"TLS_ENABLED": "1"}
	c.fileContent = `
[Main]
TLSEnabled = true
`
	return c
}

func makeInvalidConfigTLSWithNoCert() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "TLS without cert"}
	c.envVarsError = "TLS cert and key are required if TLS is enabled"
	c.envVars = map[string]string{"TLS_ENABLED": "1", "TLS_KEY": "key"}
	c.fileContent = `
[Main]
TLSEnabled = true
TLSKey = keyfile
`
	return c
}

func makeInvalidConfigTLSWithNoKey() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "TLS without key"}
	c.envVarsError = "TLS cert and key are required if TLS is enabled"
	c.envVars = map[string]string{"TLS_ENABLED": "1", "TLS_CERT": "cert"}
	c.fileContent = `
[Main]
TLSEnabled = true
TLSCert = certfile
`
	return c
}

func makeInvalidConfigTLSVersion() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "bad TLS version"}
	c.envVarsError = "not a valid TLS version"
	c.envVars = map[string]string{"TLS_ENABLED": "1", "TLS_MIN_VERSION": "x"}
	c.fileContent = `
[Main]
TLSEnabled = true
TLSMinVersion = x
`
	return c
}

func makeInvalidConfigAutoConfKeyWithEnvironments() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "auto-conf key with environments"}
	c.envVarsError = errAutoConfWithEnvironments.Error()
	c.envVars = map[string]string{
		"AUTO_CONFIG_KEY": "autokey",
		"LD_ENV_envname":  "sdk-key",
	}
	c.fileContent = `
[AutoConfig]
Key = autokey

[Environment "envname"]
SDKKey = sdk-key
`
	return c
}

func makeInvalidConfigAutoConfAllowedOriginWithNoKey() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "auto-conf allowed origin with no key"}
	c.envVarsError = errAutoConfPropertiesWithNoKey.Error()
	c.envVars = map[string]string{
		"ENV_ALLOWED_ORIGIN": "http://origin",
	}
	c.fileContent = `
[AutoConfig]
EnvAllowedOrigin = http://origin
`
	return c
}

func makeInvalidConfigAutoConfAllowedHeaderWithNoKey() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "auto-conf allowed header with no key"}
	c.envVarsError = errAutoConfPropertiesWithNoKey.Error()
	c.envVars = map[string]string{
		"ENV_ALLOWED_HEADER": "Timestamp",
	}
	c.fileContent = `
[AutoConfig]
EnvAllowedHeader = Timestamp
`
	return c
}

func makeInvalidConfigAutoConfPrefixWithNoKey() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "auto-conf prefix with no key"}
	c.envVarsError = errAutoConfPropertiesWithNoKey.Error()
	c.envVars = map[string]string{
		"ENV_DATASTORE_PREFIX": "prefix",
	}
	c.fileContent = `
[AutoConfig]
EnvDatastorePrefix = prefix
`
	return c
}

func makeInvalidConfigAutoConfTableNameWithNoKey() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "auto-conf table name with no key"}
	c.envVarsError = errAutoConfPropertiesWithNoKey.Error()
	c.envVars = map[string]string{
		"ENV_DATASTORE_TABLE_NAME": "table",
	}
	c.fileContent = `
[AutoConfig]
EnvDatastoreTableName = table
`
	return c
}

func makeInvalidConfigFileDataWithAutoConfKey() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "file data source with auto-config key"}
	c.envVarsError = errFileDataWithAutoConf.Error()
	c.envVars = map[string]string{
		"FILE_DATA_SOURCE": "my-file-path",
		"AUTO_CONFIG_KEY":  "autokey",
	}
	c.fileContent = `
[OfflineMode]
FileDataSource = my-file-path

[AutoConfig]
Key = autokey
`
	return c
}

func makeInvalidConfigFileDataWithEnvironments() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "file data source with environments"}
	c.envVarsError = errOfflineModeWithEnvironments.Error()
	c.envVars = map[string]string{
		"FILE_DATA_SOURCE": "my-file-path",
		"LD_ENV_envname":   "sdk-key",
	}
	c.fileContent = `
[OfflineMode]
FileDataSource = my-file-path

[Environment "envname"]
SDKKey = sdk-key
`
	return c
}

func makeInvalidConfigOfflineModeAllowedOriginWithNoFile() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "offline mode allowed origin with no file"}
	c.fileError = errOfflineModePropertiesWithNoFile.Error()
	c.fileContent = `
[OfflineMode]
EnvAllowedOrigin = http://origin
`
	return c
}

func makeInvalidConfigOfflineModeAllowedHeaderWithNoFile() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "offline mode allowed header with no file"}
	c.fileError = errOfflineModePropertiesWithNoFile.Error()
	c.fileContent = `
[OfflineMode]
EnvAllowedHeader = Timestamp
`
	return c
}

func makeInvalidConfigOfflineModePrefixWithNoFile() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "offline mode prefix with no file"}
	c.fileError = errOfflineModePropertiesWithNoFile.Error()
	c.fileContent = `
[OfflineMode]
EnvDatastorePrefix = prefix
`
	return c
}

func makeInvalidConfigOfflineModeTableNameWithNoFile() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "offline mode table name with no file"}
	c.fileError = errOfflineModePropertiesWithNoFile.Error()
	c.fileContent = `
[OfflineMode]
EnvDatastoreTableName = table
`
	return c
}

func makeInvalidConfigOfflineModeWithMonitoringInterval(interval string) testDataInvalidConfig {
	c := testDataInvalidConfig{name: "offline mode table name with no file"}
	c.fileError = errInvalidFileDataSourceMonitoringInterval.Error()
	c.fileContent = `
[OfflineMode]
fileDataSource = foo.tar.gz
fileDataSourceMonitoringInterval = ` + interval + `

`
	return c
}

func makeInvalidConfigCredentialCleanupInterval(interval string) testDataInvalidConfig {
	c := testDataInvalidConfig{name: "credential cleanup interval with invalid value"}
	c.fileError = errInvalidCredentialCleanupInterval.Error()
	c.fileContent = `
[Main]
expiredCredentialCleanupInterval = ` + interval + `
`
	return c
}

func makeInvalidConfigRedisInvalidHostname() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Redis - invalid hostname"}
	c.envVarsError = "invalid Redis hostname"
	c.envVars = map[string]string{
		"USE_REDIS":  "1",
		"REDIS_HOST": "\\",
	}
	c.fileContent = `
[Redis]
Host = "\\"
`
	return c
}

func makeInvalidConfigRedisInvalidDockerPort() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Redis - Docker port syntax with invalid port"}
	c.envVarsError = "REDIS_PORT: not a valid integer"
	c.envVars = map[string]string{
		"USE_REDIS":  "1",
		"REDIS_PORT": "tcp://redishost:xxx",
	}
	return c
}

func makeInvalidConfigRedisConflictingParams() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Redis - conflicting parameters"}
	c.envVarsError = "please specify Redis URL or host/port, but not both"
	c.envVars = map[string]string{
		"USE_REDIS":  "1",
		"REDIS_HOST": "redishost",
		"REDIS_URL":  "http://redishost:6400",
	}
	c.fileContent = `
[Redis]
Host = "redishost"
Url = "http://redishost:6400"
`
	return c
}

func makeInvalidConfigRedisNoPrefix() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Redis - multiple environments, prefix not defined"}
	c.envVarsError = errEnvWithoutDBDisambiguation("env2", false).Error()
	c.envVars = map[string]string{
		"LD_ENV_env1":    "key1",
		"LD_PREFIX_env1": "prefix1",
		"LD_ENV_env2":    "key2",
		"USE_REDIS":      "1",
		"REDIS_URL":      "redis://localhost:6379",
	}
	c.fileContent = `
[Environment "env1"]
SdkKey = key1
Prefix = prefix1

[Environment "env2"]
SdkKey = key2

[Redis]
URL = redis://localhost:6379
`
	return c
}

func makeInvalidConfigRedisDuplicatePrefix() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Redis - multiple environments, same prefix"}
	c.envVarsError = errEnvsShareDBNamespace("env1", "env2", dbNamespace{prefix: "shared"}, false).Error()
	c.envVars = map[string]string{
		"LD_ENV_env1":    "key1",
		"LD_PREFIX_env1": "shared",
		"LD_ENV_env2":    "key2",
		"LD_PREFIX_env2": "shared",
		"USE_REDIS":      "1",
		"REDIS_URL":      "redis://localhost:6379",
	}
	c.fileContent = `
[Environment "env1"]
SdkKey = key1
Prefix = shared

[Environment "env2"]
SdkKey = key2
Prefix = shared

[Redis]
URL = redis://localhost:6379
`
	return c
}

func makeInvalidConfigRedisAutoConfNoPrefix() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Redis - auto-configuration, prefix not defined"}
	c.envVarsError = errAutoConfWithoutDBDisambig.Error()
	c.envVars = map[string]string{
		"AUTO_CONFIG_KEY": "autokey",
		"USE_REDIS":       "1",
		"REDIS_URL":       "redis://localhost:6379",
	}
	c.fileContent = `
[AutoConfig]
Key = autokey

[Redis]
URL = redis://localhost:6379
`
	return c
}

func makeInvalidConfigConsulNoPrefix() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Consul - multiple environments, prefix not defined"}
	c.envVarsError = errEnvWithoutDBDisambiguation("env2", false).Error()
	c.envVars = map[string]string{
		"LD_ENV_env1":    "key1",
		"LD_PREFIX_env1": "prefix1",
		"LD_ENV_env2":    "key2",
		"USE_CONSUL":     "1",
	}
	c.fileContent = `
[Environment "env1"]
SdkKey = key1
Prefix = prefix1

[Environment "env2"]
SdkKey = key2

[Consul]
Host = localhost
`
	return c
}

func makeInvalidConfigConsulDuplicatePrefix() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Consul - multiple environments, same prefix"}
	c.envVarsError = errEnvsShareDBNamespace("env1", "env2", dbNamespace{prefix: "shared"}, false).Error()
	c.envVars = map[string]string{
		"LD_ENV_env1":    "key1",
		"LD_PREFIX_env1": "shared",
		"LD_ENV_env2":    "key2",
		"LD_PREFIX_env2": "shared",
		"USE_CONSUL":     "1",
	}
	c.fileContent = `
[Environment "env1"]
SdkKey = key1
Prefix = shared

[Environment "env2"]
SdkKey = key2
Prefix = shared

[Consul]
Host = localhost
`
	return c
}

func makeInvalidConfigConsulAutoConfNoPrefix() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Consul - auto-configuration, prefix not defined"}
	c.envVarsError = errAutoConfWithoutDBDisambig.Error()
	c.envVars = map[string]string{
		"AUTO_CONFIG_KEY": "autokey",
		"USE_CONSUL":      "1",
	}
	c.fileContent = `
[AutoConfig]
Key = autokey

[Consul]
Host = localhost
`
	return c
}

func makeInvalidConfigConsulTokenAndTokenFile() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "Consul - token and token file both specified"}
	c.envVarsError = errConsulTokenAndTokenFile.Error()
	c.envVars = map[string]string{
		"USE_CONSUL":        "1",
		"CONSUL_TOKEN":      "abc",
		"CONSUL_TOKEN_FILE": "def",
	}
	c.fileContent = `
[Consul]
Host = localhost
Token = abc
TokenFile = def
`
	return c
}

func makeInvalidConfigDynamoDBNoPrefixOrTableName() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "DynamoDB - multiple environments, prefix and table name not defined"}
	c.envVarsError = errEnvWithoutDBDisambiguation("env2", true).Error()
	c.envVars = map[string]string{
		"LD_ENV_env1":    "key1",
		"LD_PREFIX_env1": "prefix1",
		"LD_ENV_env2":    "key2",
		"USE_DYNAMODB":   "1",
	}
	c.fileContent = `
[Environment "env1"]
SdkKey = key1
Prefix = prefix1

[Environment "env2"]
SdkKey = key2

[DynamoDB]
Enabled = true
`
	return c
}

// An environment's TableName that matches the global table resolves to the same table as an environment
// that relies on the global table, so the two collide if their prefixes match.
func makeInvalidConfigDynamoDBDuplicatePrefixInGlobalTable() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "DynamoDB - multiple environments, same prefix in the same table"}
	c.envVarsError = errEnvsShareDBNamespace("env1", "env2",
		dbNamespace{tableName: "global-table", prefix: "shared"}, true).Error()
	c.envVars = map[string]string{
		"LD_ENV_env1":        "key1",
		"LD_PREFIX_env1":     "shared",
		"LD_TABLE_NAME_env1": "global-table",
		"LD_ENV_env2":        "key2",
		"LD_PREFIX_env2":     "shared",
		"USE_DYNAMODB":       "1",
		"DYNAMODB_TABLE":     "global-table",
	}
	c.fileContent = `
[Environment "env1"]
SdkKey = key1
Prefix = shared
TableName = global-table

[Environment "env2"]
SdkKey = key2
Prefix = shared

[DynamoDB]
Enabled = true
TableName = global-table
`
	return c
}

func makeInvalidConfigDynamoDBDuplicateTableNameWithoutPrefix() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "DynamoDB - multiple environments, same table name and no prefix"}
	c.envVarsError = errEnvsShareDBNamespace("env1", "env2", dbNamespace{tableName: "table1"}, true).Error()
	c.envVars = map[string]string{
		"LD_ENV_env1":        "key1",
		"LD_TABLE_NAME_env1": "table1",
		"LD_ENV_env2":        "key2",
		"LD_TABLE_NAME_env2": "table1",
		"USE_DYNAMODB":       "1",
	}
	c.fileContent = `
[Environment "env1"]
SdkKey = key1
TableName = table1

[Environment "env2"]
SdkKey = key2
TableName = table1

[DynamoDB]
Enabled = true
`
	return c
}

func makeInvalidConfigDynamoDBAutoConfNoPrefixOrTableName() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "DynamoDB - auto-configuration, prefix and table name not defined"}
	c.envVarsError = errAutoConfWithoutDBDisambig.Error()
	c.envVars = map[string]string{
		"AUTO_CONFIG_KEY": "autokey",
		"USE_DYNAMODB":    "1",
	}
	c.fileContent = `
[AutoConfig]
Key = autokey

[DynamoDB]
Enabled = true
`
	return c
}

func makeInvalidConfigMultipleDatabases() testDataInvalidConfig {
	c := testDataInvalidConfig{name: "multiple databases are enabled"}
	c.envVarsError = "multiple databases are enabled (Redis, Consul, DynamoDB); only one is allowed"
	c.envVars = map[string]string{
		"USE_REDIS":    "1",
		"USE_CONSUL":   "1",
		"USE_DYNAMODB": "1",
	}
	c.fileContent = `
[Redis]
Host = "localhost"

[Consul]
Host = "consulhost"

[DynamoDB]
Enabled = true
`
	return c
}
