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

func TestJDBCParametersUnsetRendersNoMigrationEnv(t *testing.T) {
	for name, params := range map[string]map[string]string{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			p := basePlatform()
			p.Spec.Database.JDBCParameters = params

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
		})
	}
}

func TestJDBCParametersRenderOnCoreAndScheduler(t *testing.T) {
	p := basePlatform()
	p.Spec.Database.JDBCParameters = map[string]string{"socketTimeout": "30"}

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

func TestJDBCParametersFollowTheManagedPooler(t *testing.T) {
	p := managedDBPlatform(func(p *otilmv1alpha1.Platform) {
		p.Spec.Database.PgBouncer = &otilmv1alpha1.PgBouncerSpec{Managed: true}
		p.Spec.Database.JDBCParameters = map[string]string{"socketTimeout": "30"}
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

func TestJDBCParametersUserEnvOverrideWins(t *testing.T) {
	p := basePlatform()
	p.Spec.Database.JDBCParameters = map[string]string{"socketTimeout": "30"}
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
