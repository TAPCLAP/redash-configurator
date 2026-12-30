// Package config loads the configurator settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Supported values of SOURCE_<ID>_DBTYPE. They match the Redash data source types.
const (
	TypeMySQL   = "mysql"
	TypeMongoDB = "mongodb"
)

const defaultSyncInterval = 5 * time.Minute

var readPreferences = []string{"primary", "primaryPreferred", "secondary", "secondaryPreferred", "nearest"}

// sourceNameKey matches SOURCE_<ID>_NAME and not SOURCE_<ID>_DBNAME.
var sourceNameKey = regexp.MustCompile(`^SOURCE_([A-Z0-9_]+)_NAME$`)

// Config is the process configuration.
type Config struct {
	RedashURL    string
	APIKey       string
	SyncInterval time.Duration
	Sources      []Source
}

// Source is one data source. EnvID is the SOURCE_<ID> key and is not the Redash name.
// Host, Port, and SSLCACert are set for MySQL only. ConnectionString, ReplicaSetName,
// ReadPreference, and Flatten are set for MongoDB only; the last three are empty when unmanaged.
type Source struct {
	EnvID       string
	Name        string
	Host        string
	Port        int
	User        string
	Password    string
	DBName      string
	DBType      string
	SSLCACert   string
	WriteGroups []string
	ReadGroups  []string

	ConnectionString string
	ReplicaSetName   string
	ReadPreference   string
	Flatten          string
}

// Load reads configuration from the process environment.
func Load() (Config, error) {
	env := make(map[string]string)
	for _, kv := range os.Environ() {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		env[key] = value
	}
	return Parse(env)
}

// Parse builds a Config from an environment map.
func Parse(env map[string]string) (Config, error) {
	var errs []error

	rawURL := strings.TrimSpace(env["REDASH_URL"])
	redashURL, urlErr := parseRedashURL(rawURL)
	if urlErr != nil {
		errs = append(errs, urlErr)
	}

	apiKey := strings.TrimSpace(env["REDASH_API_KEY"])
	if apiKey == "" {
		errs = append(errs, errors.New("REDASH_API_KEY is required"))
	}

	interval := defaultSyncInterval
	if raw := strings.TrimSpace(env["SYNC_INTERVAL"]); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("SYNC_INTERVAL: %w", err))
		} else if parsed <= 0 {
			errs = append(errs, errors.New("SYNC_INTERVAL must be greater than zero"))
		} else {
			interval = parsed
		}
	}

	ids := sourceIDs(env)
	sources := make([]Source, 0, len(ids))
	for _, id := range ids {
		src, err := parseSource(env, id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sources = append(sources, src)
	}
	if len(ids) == 0 {
		errs = append(errs, errors.New("no data sources found: set SOURCE_<ID>_NAME"))
	}
	errs = append(errs, duplicateNames(sources)...)

	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return Config{
		RedashURL:    redashURL,
		APIKey:       apiKey,
		SyncInterval: interval,
		Sources:      sources,
	}, nil
}

func parseRedashURL(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("REDASH_URL is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", errors.New("REDASH_URL must be an absolute http or https URL")
	}
	return strings.TrimRight(raw, "/"), nil
}

func sourceIDs(env map[string]string) []string {
	ids := make([]string, 0)
	for key := range env {
		match := sourceNameKey.FindStringSubmatch(key)
		if match == nil {
			continue
		}
		ids = append(ids, match[1])
	}
	sort.Strings(ids)
	return ids
}

func parseSource(env map[string]string, id string) (Source, error) {
	var errs []error
	require := func(field string) string {
		value := env[envKey(id, field)]
		if field != "PASSWORD" {
			value = strings.TrimSpace(value)
		}
		if value == "" {
			errs = append(errs, fmt.Errorf("%s is required", envKey(id, field)))
		}
		return value
	}

	src := Source{
		EnvID:    id,
		Name:     require("NAME"),
		User:     require("USER"),
		Password: require("PASSWORD"),
		DBName:   require("DBNAME"),
	}

	switch dbType := require("DBTYPE"); strings.ToLower(dbType) {
	case TypeMySQL:
		src.DBType = TypeMySQL
		src.Host = require("HOST")
		if portRaw := require("PORT"); portRaw != "" {
			port, err := strconv.Atoi(portRaw)
			if err != nil || port < 1 || port > 65535 {
				errs = append(errs, fmt.Errorf("%s must be a TCP port", envKey(id, "PORT")))
			}
			src.Port = port
		}
		src.SSLCACert = strings.TrimSpace(env[envKey(id, "SSL_CACERT")])
	case TypeMongoDB:
		src.DBType = TypeMongoDB
		src.ConnectionString = require("CONNECTION_STRING")
		if err := checkConnectionString(src.ConnectionString); err != nil {
			errs = append(errs, fmt.Errorf("%s %w", envKey(id, "CONNECTION_STRING"), err))
		}
		src.ReplicaSetName = strings.TrimSpace(env[envKey(id, "REPLICA_SET")])
		if raw := strings.TrimSpace(env[envKey(id, "READ_PREFERENCE")]); raw != "" {
			if !slices.Contains(readPreferences, raw) {
				errs = append(errs, fmt.Errorf("%s must be one of %s", envKey(id, "READ_PREFERENCE"), strings.Join(readPreferences, ", ")))
			}
			src.ReadPreference = raw
		}
		if raw := strings.TrimSpace(env[envKey(id, "FLATTEN")]); raw != "" {
			switch strings.ToLower(raw) {
			case "true":
				src.Flatten = "True"
			case "false":
				src.Flatten = "False"
			default:
				errs = append(errs, fmt.Errorf("%s must be true or false", envKey(id, "FLATTEN")))
			}
		}
	case "":
		// require has already reported the missing DBTYPE.
	default:
		errs = append(errs, fmt.Errorf("%s: only mysql and mongodb are supported", envKey(id, "DBTYPE")))
	}

	writeGroups := splitGroups(env[envKey(id, "WRITE_GROUPS")])
	readGroups := splitGroups(env[envKey(id, "READ_GROUPS")])
	if overlap := groupOverlap(writeGroups, readGroups); overlap != "" {
		errs = append(errs, fmt.Errorf("%s: group %q is in both write and read groups", envKey(id, "NAME"), overlap))
	}

	if len(errs) > 0 {
		return Source{}, errors.Join(errs...)
	}
	src.WriteGroups = writeGroups
	src.ReadGroups = readGroups
	return src, nil
}

// checkConnectionString rejects credentials inside the string: Redash does not mask it.
// The error must not repeat the value, which may hold a password.
func checkConnectionString(raw string) error {
	if raw == "" {
		return nil
	}
	if !strings.HasPrefix(raw, "mongodb://") && !strings.HasPrefix(raw, "mongodb+srv://") {
		return errors.New("must start with mongodb:// or mongodb+srv://")
	}
	if strings.Contains(raw, "@") {
		return errors.New("must not contain a user or password: set them in _USER and _PASSWORD")
	}
	return nil
}

func envKey(id, field string) string {
	return "SOURCE_" + id + "_" + field
}

func splitGroups(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func groupOverlap(write, read []string) string {
	seen := make(map[string]struct{}, len(write))
	for _, name := range write {
		seen[name] = struct{}{}
	}
	for _, name := range read {
		if _, ok := seen[name]; ok {
			return name
		}
	}
	return ""
}

func duplicateNames(sources []Source) []error {
	seen := make(map[string]string, len(sources))
	var errs []error
	for _, src := range sources {
		if prev, ok := seen[src.Name]; ok {
			errs = append(errs, fmt.Errorf("data source name %q is set by both SOURCE_%s_NAME and SOURCE_%s_NAME", src.Name, prev, src.EnvID))
			continue
		}
		seen[src.Name] = src.EnvID
	}
	return errs
}
