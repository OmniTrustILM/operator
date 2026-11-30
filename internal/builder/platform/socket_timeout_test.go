/*
Copyright The ILM Authors.

SPDX-License-Identifier: Apache-2.0
*/

package platform

import (
	"testing"

	otilmv1alpha1 "github.com/OmniTrustILM/operator/api/v1alpha1"
	"github.com/OmniTrustILM/operator/internal/builder/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

const (
	flywayURLEnv    = "SPRING_FLYWAY_URL"
	liquibaseURLEnv = "SPRING_LIQUIBASE_URL"
	migrationSuffix = "&logServerErrorDetail=false&socketTimeout=0"
)

// assertMigrationCredsMirrorJDBC asserts the migration user/password come from the same
// Secret and keys as JDBC_USERNAME/JDBC_PASSWORD.
func assertMigrationCredsMirrorJDBC(t *testing.T, refs []common.SecretEnvRef, userEnv, passEnv string) {
	t.Helper()
	for jdbcEnv, migEnv := range map[string]string{"JDBC_USERNAME": userEnv, "JDBC_PASSWORD": passEnv} {
		want, ok := secretEnvFor(refs, jdbcEnv)
		require.True(t, ok, jdbcEnv)
		got, ok := secretEnvFor(refs, migEnv)
		require.True(t, ok, migEnv)
		assert.Equal(t, want.SecretName, got.SecretName, migEnv)
		assert.Equal(t, want.SecretKey, got.SecretKey, migEnv)
	}
}

func TestSocketTimeoutUnsetRendersNoMigrationEnv(t *testing.T) {
	p := basePlatform()

	core := ResolveCore(p)
	url, _ := envValue(core.Env, "JDBC_URL")
	assert.Equal(t, testJDBCURL, url)
	_, ok := envValue(core.Env, flywayURLEnv)
	assert.False(t, ok)
	_, ok = secretEnvFor(core.SecretEnv, "SPRING_FLYWAY_USER")
	assert.False(t, ok)

	sched := ResolveScheduler(p)
	_, ok = envValue(sched.Env, liquibaseURLEnv)
	assert.False(t, ok)
	_, ok = secretEnvFor(sched.SecretEnv, "SPRING_LIQUIBASE_PASSWORD")
	assert.False(t, ok)
}

func TestSocketTimeoutRendersOnCoreAndScheduler(t *testing.T) {
	p := basePlatform()
	p.Spec.Database.SocketTimeoutSeconds = ptr.To[int32](30)

	core := ResolveCore(p)
	url, _ := envValue(core.Env, "JDBC_URL")
	assert.Equal(t, testJDBCURL+"&socketTimeout=30", url)
	flyway, ok := envValue(core.Env, flywayURLEnv)
	require.True(t, ok)
	assert.Equal(t, testJDBCURL+migrationSuffix, flyway)
	assertMigrationCredsMirrorJDBC(t, core.SecretEnv, "SPRING_FLYWAY_USER", "SPRING_FLYWAY_PASSWORD")

	sched := ResolveScheduler(p)
	url, _ = envValue(sched.Env, "JDBC_URL")
	assert.Equal(t, testJDBCURL+"&socketTimeout=30", url)
	liquibase, ok := envValue(sched.Env, liquibaseURLEnv)
	require.True(t, ok)
	assert.Equal(t, testJDBCURL+migrationSuffix, liquibase)
	assertMigrationCredsMirrorJDBC(t, sched.SecretEnv, "SPRING_LIQUIBASE_USER", "SPRING_LIQUIBASE_PASSWORD")
}

func TestSocketTimeoutFollowsTheManagedPooler(t *testing.T) {
	p := managedDBPlatform(func(p *otilmv1alpha1.Platform) {
		p.Spec.Database.PgBouncer = &otilmv1alpha1.PgBouncerSpec{Managed: true}
		p.Spec.Database.SocketTimeoutSeconds = ptr.To[int32](30)
	})
	db := ResolveDatabaseConnection(p)
	base := wiringFor(p).DatabaseURL(db.Host, db.Port, db.Name)

	core := ResolveCore(p)
	url, _ := envValue(core.Env, "JDBC_URL")
	assert.Equal(t, base+"&socketTimeout=30", url)
	assert.Contains(t, url, "pooler")
	flyway, _ := envValue(core.Env, flywayURLEnv)
	assert.Equal(t, base+migrationSuffix, flyway)
	assertMigrationCredsMirrorJDBC(t, core.SecretEnv, "SPRING_FLYWAY_USER", "SPRING_FLYWAY_PASSWORD")
}

func TestSocketTimeoutUserEnvOverrideWins(t *testing.T) {
	p := basePlatform()
	p.Spec.Database.SocketTimeoutSeconds = ptr.To[int32](30)
	p.Spec.Core.Env = []otilmv1alpha1.EnvVar{{Name: flywayURLEnv, Value: "jdbc:postgresql://other/db"}}

	core := ResolveCore(p)
	var last string
	for _, e := range core.Env {
		if e.Name == flywayURLEnv {
			last = e.Value
		}
	}
	assert.Equal(t, "jdbc:postgresql://other/db", last, "the user's entry comes last and wins")
}

func TestSocketTimeoutLeavesMigrationsToAnOverriddenDatasource(t *testing.T) {
	p := basePlatform()
	p.Spec.Database.SocketTimeoutSeconds = ptr.To[int32](30)
	p.Spec.Core.Env = []otilmv1alpha1.EnvVar{{Name: "JDBC_URL", Value: "jdbc:postgresql://other/db"}}
	jdbcPassword := "JDBC_PASSWORD"
	p.Spec.Scheduler.SecretRefs = []otilmv1alpha1.SecretRef{{
		Name: "other-db", Type: otilmv1alpha1.RefTypeEnv,
		Keys: []otilmv1alpha1.RefKeyMapping{{SecretKey: "password", EnvVar: &jdbcPassword}},
	}}

	core := ResolveCore(p)
	_, ok := envValue(core.Env, flywayURLEnv)
	assert.False(t, ok, "Core's own JDBC_URL keeps Flyway on the main datasource")
	_, ok = secretEnvFor(core.SecretEnv, "SPRING_FLYWAY_USER")
	assert.False(t, ok)

	sched := ResolveScheduler(p)
	_, ok = envValue(sched.Env, liquibaseURLEnv)
	assert.False(t, ok, "the scheduler's own JDBC_PASSWORD keeps Liquibase on the main datasource")

}

// Entries the generated datasource env shadows do not change the datasource, so the migration
// connection stays: fleet-wide env renders before it, and a component's plain credential env
// before the generated Secret references.
func TestSocketTimeoutIgnoresShadowedDatasourceEnv(t *testing.T) {
	p := basePlatform()
	p.Spec.Database.SocketTimeoutSeconds = ptr.To[int32](30)
	p.Spec.AdditionalEnv = []otilmv1alpha1.EnvVar{{Name: "JDBC_URL", Value: "jdbc:postgresql://other/db"}}
	p.Spec.Scheduler.Env = []otilmv1alpha1.EnvVar{{Name: "JDBC_USERNAME", Value: "other"}}

	_, ok := envValue(ResolveCore(p).Env, flywayURLEnv)
	assert.True(t, ok, "a fleet-wide JDBC_URL is shadowed by Core's generated one")
	_, ok = envValue(ResolveScheduler(p).Env, liquibaseURLEnv)
	assert.True(t, ok, "a plain JDBC_USERNAME is shadowed by the generated Secret reference")
}

// A keyed ref names its env var after the key when it maps none, and a volume ref renders no
// env; the override check follows the rendered names.
func TestSocketTimeoutOverrideFollowsRenderedRefNames(t *testing.T) {
	p := basePlatform()
	p.Spec.Database.SocketTimeoutSeconds = ptr.To[int32](30)
	p.Spec.Core.SecretRefs = []otilmv1alpha1.SecretRef{{
		Name: "my-db", Type: otilmv1alpha1.RefTypeEnv,
		Keys: []otilmv1alpha1.RefKeyMapping{{SecretKey: "JDBC_PASSWORD"}},
	}}
	jdbcURL := "JDBC_URL"
	mountPath := "/etc/db"
	p.Spec.Scheduler.ConfigMapRefs = []otilmv1alpha1.ConfigMapRef{{
		Name: "db-files", Type: otilmv1alpha1.RefTypeVolume, MountPath: &mountPath,
		Keys: []otilmv1alpha1.ConfigMapKeyMapping{{ConfigMapKey: "url", EnvVar: &jdbcURL}},
	}}

	_, ok := envValue(ResolveCore(p).Env, flywayURLEnv)
	assert.False(t, ok, "a keyed ref without envVar renders JDBC_PASSWORD and takes the datasource over")
	_, ok = envValue(ResolveScheduler(p).Env, liquibaseURLEnv)
	assert.True(t, ok, "a volume ref renders no env, so the migration connection stays")
}

// Without a credentials Secret the migration connection could not log in, so none is rendered.
func TestSocketTimeoutRendersNoMigrationConnectionWithoutCredentials(t *testing.T) {
	p := basePlatform()
	p.Spec.Database.SocketTimeoutSeconds = ptr.To[int32](30)
	p.Spec.Database.Credentials = nil

	core := ResolveCore(p)
	url, _ := envValue(core.Env, "JDBC_URL")
	assert.Equal(t, testJDBCURL+"&socketTimeout=30", url, "the timeout itself still applies")
	_, ok := envValue(core.Env, flywayURLEnv)
	assert.False(t, ok)
	_, ok = envValue(ResolveScheduler(p).Env, liquibaseURLEnv)
	assert.False(t, ok)
}
