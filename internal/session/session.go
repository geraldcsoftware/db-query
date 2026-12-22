// Package session resolves a host's adapter and credential once, and runs
// queries against it over one connection (Session). internal/cli's command
// implementations call Setup, New and RunOnce, so host/credential resolution
// and query execution are defined exactly once.
package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/geraldcsoftware/db-query/internal/adapter"
	"github.com/geraldcsoftware/db-query/internal/config"
	"github.com/geraldcsoftware/db-query/internal/credential"
	"github.com/geraldcsoftware/db-query/internal/dblist"
	"github.com/geraldcsoftware/db-query/internal/render"
	"github.com/geraldcsoftware/db-query/internal/schema"
)

// CommonFlags carries the five flags shared by every db-query command
// (--host, --config, --output, --timeout, --database), mirroring
// internal/cli's unexported commonFlags shape.
type CommonFlags struct {
	Host     string
	Config   string
	Output   string
	Timeout  time.Duration
	Database string
}

// Resolved bundles a host's adapter, its resolved credential, and the merged
// host config — the setup shared by every query-running command.
type Resolved struct {
	Adapter adapter.Adapter
	Cred    credential.Credential
	Host    config.HostConfig // after MergeCredential; Host/Database are final
}

// LoadConfig loads the config file at path, or the default location when
// path is empty.
func LoadConfig(path string) (config.Config, error) {
	if path == "" {
		path = config.DefaultPath()
	}
	if path == "" {
		return config.Config{}, fmt.Errorf("cannot determine config path; set --config or DB_QUERY_CONFIG")
	}
	return config.Load(path)
}

// Setup validates the output format and host flag, loads config, selects
// the adapter, resolves the credential lazily (only this host's secret is
// touched), and merges it into the host config. On any failure it renders
// the error and returns exit code 1.
func Setup(c CommonFlags, stderr io.Writer) (Resolved, int) {
	if err := render.Valid(c.Output); err != nil {
		render.Error(stderr, c.Output, err.Error())
		return Resolved{}, 1
	}
	if c.Host == "" {
		render.Error(stderr, c.Output, "--host is required (pass --host/-H before or after the command, or export DB_QUERY_HOST)")
		return Resolved{}, 1
	}
	cfg, err := LoadConfig(c.Config)
	if err != nil {
		render.Error(stderr, c.Output, err.Error())
		return Resolved{}, 1
	}
	host, err := cfg.Host(c.Host)
	if err != nil {
		render.Error(stderr, c.Output, err.Error())
		return Resolved{}, 1
	}
	a, err := adapter.For(host.Provider)
	if err != nil {
		render.Error(stderr, c.Output, err.Error())
		return Resolved{}, 1
	}
	cred, err := resolveCredential(cfg, host)
	if err != nil {
		render.Error(stderr, c.Output, err.Error())
		return Resolved{}, 1
	}
	host = config.MergeCredential(host, cred)
	// --database/-d overrides the host's configured database (and any value a
	// resolver supplied), so one host entry can reach sibling databases on the
	// same server without a second config block.
	if c.Database != "" {
		host.Database = c.Database
	}
	return Resolved{Adapter: a, Cred: cred, Host: host}, 0
}

// RefreshSchemaHint follows a schema error in the user's own query. It names
// the schema command, not a re-run of the query: the error comes from the live
// database, so the same query fails again whatever the cache holds, and on SQL
// Server it fails at the pre-check, before query's own --refresh-schema acts.
const RefreshSchemaHint = "hint: check the table and column names; db-query schema --refresh-schema lists the current ones (use the same host and database)"

// RunOnce runs a query against a resolved host and returns its result,
// applying the exit-code contract: 1 (the submission could not be sent, or
// the reply could not be read), 2 (the run could not happen: it timed out or
// was cancelled), 3 (schema error), 4 (other SQL error),
// 0 (result sets valid). It renders any error itself. When hintRefresh is set
// a schema error also hints at --refresh-schema; the internal schema build
// passes false, since that hint only makes sense for the user's query.
//
// The run uses s's connection, opening it if this is the first, so the
// commands that run several queries against one host (a schema build and then
// the query itself) connect once.
func RunOnce(s *Session, q adapter.Query, c CommonFlags, hintRefresh bool, stderr io.Writer) (adapter.Result, int) {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()
	res, err := s.Run(ctx, q)
	var local *adapter.LocalError
	var query *adapter.QueryError
	switch {
	case err == nil:
		return res, 0
	case errors.As(err, &local):
		render.Error(stderr, c.Output, err.Error())
		return adapter.Result{}, 1
	case errors.As(err, &query):
		msg := query.Msg
		if !query.Schema {
			render.Error(stderr, c.Output, msg)
			return adapter.Result{}, 4
		}
		if hintRefresh {
			msg += "\n" + RefreshSchemaHint
		}
		render.Error(stderr, c.Output, msg)
		return adapter.Result{}, 3
	default:
		render.Error(stderr, c.Output, err.Error())
		return adapter.Result{}, 2
	}
}

// BuildSchema runs the provider introspection and persists the result to
// the schema cache. It is a silent side effect of the query path: the rows
// are cached, never rendered. It returns 0 on success or RunOnce's exit
// code on failure.
func BuildSchema(s *Session, cachePath string, c CommonFlags, stderr io.Writer) int {
	res, code := RunOnce(s, adapter.Query{SQL: s.Adapter.IntrospectSQL()}, c, false, stderr)
	if code != 0 {
		return code
	}
	if err := schema.Write(cachePath, adapter.First(res.Sets)); err != nil {
		render.Error(stderr, c.Output, err.Error())
		return 1
	}
	return 0
}

// ListDatabases runs a host's catalog listing and persists the names for
// --database completion, returning the rows so a caller can render them too.
// It pairs the adapter query with the cache write the same way BuildSchema
// does for introspection.
//
// The cache is keyed on the config label, not the resolved server address: the
// address may come from the credential via MergeCredential, and completion may
// never resolve one. Errors render to errOut, which a caller treating failure
// as non-fatal sets to io.Discard so nothing prints as though the command it
// was attached to had failed.
func ListDatabases(s *Session, c CommonFlags, errOut io.Writer) (adapter.Rows, int) {
	res, code := RunOnce(s, adapter.Query{SQL: s.Adapter.ListDatabasesSQL()}, c, false, errOut)
	if code != 0 {
		return adapter.Rows{}, code
	}
	rows := adapter.First(res.Sets)
	if err := dblist.Write(dblist.CachePath(s.Host.Name), DatabaseNames(rows)); err != nil {
		render.Error(errOut, c.Output, err.Error())
		return adapter.Rows{}, 1
	}
	return rows, 0
}

// DatabaseNames flattens the first column of a catalog listing into the flat
// list the cache holds. NULL and empty names cannot occur in either catalog,
// and are skipped rather than cached as empty candidates.
func DatabaseNames(rows adapter.Rows) []string {
	names := make([]string, 0, len(rows.Rows))
	for _, row := range rows.Rows {
		if len(row) == 0 || row[0] == nil || *row[0] == "" {
			continue
		}
		names = append(names, *row[0])
	}
	return names
}

// usesBWS reports whether the host resolves any secret through the bws: scheme,
// so the configured access token is fetched only when it is actually needed.
func usesBWS(host config.HostConfig) bool {
	return strings.HasPrefix(host.Credential, "bws:") || strings.HasPrefix(host.Username, "bws:")
}

// bwsOptions resolves the configured Bitwarden Secrets Manager access token
// into resolver Options, lazily: only when the host uses a bws: URI and a
// [bws].accessToken is set. The token source must be a resolver URI and must
// not itself be bws: (chicken-and-egg); an empty section leaves the token
// empty so the resolver falls back to BWS_ACCESS_TOKEN.
func bwsOptions(cfg config.Config, host config.HostConfig) (credential.Options, error) {
	if !usesBWS(host) || cfg.BWS.AccessToken == "" {
		return credential.Options{}, nil
	}
	uri := cfg.BWS.AccessToken
	if strings.HasPrefix(uri, "bws:") {
		return credential.Options{}, fmt.Errorf("bws.accessToken must not be a bws: URI (chicken-and-egg); use env:, keychain:, etc.")
	}
	if !credential.IsURI(uri) {
		return credential.Options{}, fmt.Errorf("bws.accessToken must be a credential URI (e.g. env:NAME or keychain:service), not a raw value")
	}
	tok, err := credential.ResolveScalar(uri)
	if err != nil {
		return credential.Options{}, fmt.Errorf("resolving bws.accessToken: %w", err)
	}
	return credential.Options{BWSAccessToken: tok}, nil
}

// resolveCredential produces the final neutral record for a host: password
// from the credential URI; username from explicit host config (literal or
// URI) with the resolver's own username filling the gap. The BWS access
// token is resolved lazily via bwsOptions and injected into resolution.
func resolveCredential(cfg config.Config, host config.HostConfig) (credential.Credential, error) {
	opts, err := bwsOptions(cfg, host)
	if err != nil {
		return credential.Credential{}, err
	}
	var cred credential.Credential
	if host.Credential != "" {
		cred, err = credential.ResolveWith(host.Credential, opts)
		if err != nil {
			return credential.Credential{}, fmt.Errorf("resolving credential for host %s: %w", host.Name, err)
		}
	}
	switch {
	case host.Username == "":
		// keep cred.Username (resolver-supplied, e.g. bw: or keychain:)
	case credential.IsURI(host.Username):
		u, err := credential.ResolveScalarWith(host.Username, opts)
		if err != nil {
			return credential.Credential{}, fmt.Errorf("resolving username for host %s: %w", host.Name, err)
		}
		cred.Username = u
	default:
		cred.Username = host.Username
	}
	return cred, nil
}
