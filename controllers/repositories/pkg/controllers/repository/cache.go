// Copyright 2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package repository

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/pkg/cache"
	cachetypes "github.com/kptdev/porch/pkg/cache/types"
	externalrepotypes "github.com/kptdev/porch/pkg/externalrepo/types"
	"github.com/kptdev/porch/pkg/prrstore"
	"github.com/kptdev/porch/pkg/registry/porch"
	"github.com/kptdev/porch/pkg/repository"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (r *RepositoryReconciler) createCacheFromEnv(ctx context.Context, mgr ctrl.Manager) error {
	log := ctrl.Log.WithName(r.Name())
	if err := r.validateCacheType(); err != nil {
		return err
	}
	if strings.EqualFold(r.Cfg.CacheType, string(cachetypes.CRCacheType)) {
		klog.Warning("CR cache is deprecated and will be removed in a future release; migrate to cache-type=DB")
	}

	coreClient, err := client.NewWithWatch(mgr.GetConfig(), client.Options{
		Scheme: mgr.GetScheme(),
	})
	if err != nil {
		return fmt.Errorf("failed to create client: %w", err)
	}

	// Read DB configuration from environment variables (only for DB cache)
	var dbOptions configtypes.DBCacheOptions
	if strings.ToUpper(r.Cfg.CacheType) == string(cachetypes.DBCacheType) {
		dbOptions, err = r.setupDBCacheOptionsFromEnv()
		if err != nil {
			return fmt.Errorf("failed to setup DB cache options: %w", err)
		}
	}

	// Setup cache directory for git repositories
	cacheDir := r.determineCacheDirectory()
	log.Info("Using git cache directory", "cacheDir", cacheDir)

	// Create credential resolver for git authentication
	credentialResolver, caBundleResolver := r.createCredentialResolvers(coreClient)

	// Simple user info provider for standalone controller
	userInfoProvider := &simpleUserInfoProvider{}

	options := r.buildCacheOptions(coreClient, dbOptions, cacheDir, credentialResolver, caBundleResolver, userInfoProvider)
	r.CacheOptions = options

	err = retry.OnError(
		wait.Backoff{Duration: time.Second, Factor: 1.5, Steps: 20, Cap: 30 * time.Second},
		func(err error) bool {
			klog.Warningf("failed to create repository cache: %v; wait a sec...", err)
			return true
		},
		func() error {
			var err error
			r.Cache, err = cache.GetCacheImpl(ctx, options, nil)
			return err
		},
	)
	if err != nil {
		return err
	}

	// Initialize PRRStore for v1alpha2 repos if using DB cache
	if err := r.initPRRStore(ctx); err != nil {
		klog.Warningf("failed to initialize PRRStore: %v", err)
		// Don't fail—v1alpha2 repos will fail at OpenRepository time if PRRStore is missing
	}

	// Wire PRRStore into cache for v1alpha2 repos
	if dbCache, ok := r.Cache.(cachetypes.CacheWithPRR); ok && r.PRRStore != nil {
		dbCache.SetPRRStore(r.PRRStore)
	}

	return nil
}

// validateCacheType checks if the cache type is valid for standalone controller
func (r *RepositoryReconciler) validateCacheType() error {
	cacheTypeUpper := strings.ToUpper(r.Cfg.CacheType)
	if cacheTypeUpper != string(cachetypes.DBCacheType) && cacheTypeUpper != string(cachetypes.CRCacheType) {
		return fmt.Errorf("invalid cache type: %s (must be DB or CR)", r.Cfg.CacheType)
	}
	return nil
}

// determineCacheDirectory resolves the cache directory.
// Priority: cache directory, git cache directory, user cache dir, temp dir.
func (r *RepositoryReconciler) determineCacheDirectory() string {
	log := ctrl.Log.WithName(r.Name())

	// Priority 1: Use flag value or env var if set
	if r.Cfg.CacheDirectory != "" {
		return r.Cfg.CacheDirectory
	}

	// Priority 2: User cache directory (fallback)
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		// Priority 3: Temp directory as last resort
		cacheDir = os.TempDir()
		log.V(0).Info("Cannot find user cache directory, using temporary directory", "cacheDir", cacheDir)
	}
	cacheDir = cacheDir + "/porch-repo-controller"
	return cacheDir
}

// createCredentialResolvers creates the credential and CA bundle resolvers
func (r *RepositoryReconciler) createCredentialResolvers(coreClient client.Client) (repository.CredentialResolver, repository.CredentialResolver) {
	resolverChain := []porch.Resolver{
		porch.NewBasicAuthResolver(),
		porch.NewBearerTokenAuthResolver(),
	}
	credentialResolver := porch.NewCredentialResolver(coreClient, resolverChain)
	caBundleResolver := porch.NewCredentialResolver(coreClient, []porch.Resolver{porch.NewCaBundleResolver()})
	return credentialResolver, caBundleResolver
}

// buildCacheOptions constructs the cache options from all components
func (r *RepositoryReconciler) buildCacheOptions(
	coreClient client.WithWatch,
	dbOptions configtypes.DBCacheOptions,
	cacheDir string,
	credentialResolver repository.CredentialResolver,
	caBundleResolver repository.CredentialResolver,
	userInfoProvider repository.UserInfoProvider,
) cachetypes.CacheOptions {
	return cachetypes.CacheOptions{
		CoreClient:     coreClient,
		CacheType:      cachetypes.CacheType(strings.ToUpper(r.Cfg.CacheType)),
		DBCacheOptions: dbOptions,
		ExternalRepoOptions: externalrepotypes.ExternalRepoOptions{
			LocalDirectory:             cacheDir,
			UseUserDefinedCaBundle:     r.Cfg.UseUserDefinedCaBundle,
			CredentialResolver:         credentialResolver,
			CaBundleResolver:           caBundleResolver,
			UserInfoProvider:           userInfoProvider,
			RepoOperationRetryAttempts: r.Cfg.RepoOperationRetryAttempts,
			GitCacheOptions:            r.Cfg.GitCacheOptions,
		},
		RepoPRChangeNotifier: cachetypes.NewNoOpRepoPRChangeNotifier(),
		DbPushDraftsToGit:    r.Cfg.PushDraftsToGit,
	}
}

func (r *RepositoryReconciler) setupDBCacheOptionsFromEnv() (configtypes.DBCacheOptions, error) {
	log := ctrl.Log.WithName(r.Name())
	if r.Cfg.DB.DataSource != "" {
		driver := r.Cfg.DB.Driver
		if driver == "" {
			driver = cachetypes.DefaultDBCacheDriver
		}
		// Converted so it can be used in cachetypes.CacheOptions
		opts := configtypes.DBCacheOptions(r.Cfg.DB)
		opts.Driver = driver
		return opts, nil
	}
	dbDriver := r.Cfg.DB.Driver
	dbHost := r.Cfg.Database.Host
	dbPort := r.Cfg.Database.Port
	dbName := r.Cfg.Database.Name
	dbUser := r.Cfg.Database.User
	dbUserPass := r.Cfg.Database.Password
	dbSSLMode := strings.ToLower(r.Cfg.Database.SSLMode)

	if dbDriver == "" {
		dbDriver = cachetypes.DefaultDBCacheDriver
		log.Info("DB_DRIVER not provided, using default", "dbDriver", dbDriver)
	}

	missingVars := []string{}
	if dbHost == "" {
		missingVars = append(missingVars, "DB_HOST")
	}
	if dbPort == "" {
		missingVars = append(missingVars, "DB_PORT")
	}
	if dbName == "" {
		missingVars = append(missingVars, "DB_NAME")
	}
	if dbUser == "" {
		missingVars = append(missingVars, "DB_USER")
	}
	if dbSSLMode == "" || dbSSLMode == "disable" {
		if dbUserPass == "" {
			missingVars = append(missingVars, "DB_PASSWORD")
		}
	}

	if len(missingVars) > 0 {
		return configtypes.DBCacheOptions{}, fmt.Errorf("missing required environment variables: %v", missingVars)
	}

	// Build connection string
	var connStr string
	switch dbDriver {
	case "pgx":
		if dbSSLMode == "" || dbSSLMode == "disable" {
			connStr = fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable", dbUser, dbUserPass, net.JoinHostPort(dbHost, dbPort), dbName)
		} else {
			connStr = fmt.Sprintf("postgres://%s@%s/%s?sslmode=%s", dbUser, net.JoinHostPort(dbHost, dbPort), dbName, dbSSLMode)
		}
	case "mysql":
		connStr = fmt.Sprintf("%s:%s@tcp(%s:%s)/%s", dbUser, dbUserPass, dbHost, dbPort, dbName)
	default:
		return configtypes.DBCacheOptions{}, fmt.Errorf("unsupported DB driver: %s", dbDriver)
	}

	opts := configtypes.DBCacheOptions(r.Cfg.DB)
	opts.Driver = dbDriver
	opts.DataSource = connStr

	return opts, nil
}

// initPRRStore initializes PRRStore for v1alpha2 repos using the pgpool manager.
// The pgpool manager ensures a single pool per process, shared across controllers.
func (r *RepositoryReconciler) initPRRStore(ctx context.Context) error {
	if strings.ToUpper(r.Cfg.CacheType) != string(cachetypes.DBCacheType) {
		return nil // PRRStore only for DB cache
	}

	dbOpts := r.CacheOptions.DBCacheOptions
	if dbOpts.DataSource == "" {
		return nil // No DB configured
	}

	pgxConfig, err := pgxpool.ParseConfig(dbOpts.DataSource)
	if err != nil {
		return fmt.Errorf("failed to parse DB connection string: %w", err)
	}

	if n := dbOpts.PRRStorePoolMaxConns(); n > 0 {
		pgxConfig.MaxConns = n
	}
	pgxConfig.MaxConnLifetime = dbOpts.MaxConnLifetime.Duration
	if pgxConfig.MaxConnIdleTime == 0 {
		pgxConfig.MaxConnIdleTime = time.Minute * 10
	}

	prrStore, err := prrstore.NewSQLStoreWithManager(ctx, pgxConfig)
	if err != nil {
		return fmt.Errorf("failed to initialize PRRStore: %w", err)
	}

	r.PRRStore = prrStore
	klog.V(3).Info("PRRStore initialized for repository controller")
	return nil
}

// simpleUserInfoProvider provides default user info for git commits
type simpleUserInfoProvider struct{}

func (p *simpleUserInfoProvider) GetUserInfo(ctx context.Context) *repository.UserInfo {
	return &repository.UserInfo{
		Name:  "porch-controller",
		Email: "porch-controller@kpt.dev",
	}
}
