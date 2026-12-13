/*
 * Copyright 2026 DB-Operator Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controller

import (
	"context"
	"testing"

	kindav1 "github.com/db-operator/db-operator/v2/api/v1"
	kindav1beta1 "github.com/db-operator/db-operator/v2/api/v1beta1"
	"github.com/db-operator/db-operator/v2/pkg/utils/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestUnitDbUserDeleteCredentials(t *testing.T) {
	dbcr := &kindav1beta1.Database{
		Status: kindav1beta1.DatabaseStatus{
			DatabaseName: "test-database",
			Engine:       "postgres",
		},
	}

	t.Run("uses the username recorded in status", func(t *testing.T) {
		dbusercr := &kindav1beta1.DbUser{
			Status: kindav1beta1.DbUserStatus{UserName: "status-user"},
		}

		creds, err := dbUserDeleteCredentials(dbusercr, dbcr, nil)
		require.NoError(t, err)
		assert.Equal(t, "test-database", creds.Name)
		assert.Equal(t, "status-user", creds.Username)
	})

	t.Run("uses the Secret for a legacy DbUser", func(t *testing.T) {
		dbusercr := &kindav1beta1.DbUser{}
		secret := &corev1.Secret{Data: map[string][]byte{
			"POSTGRES_DB":       []byte("secret-database"),
			"POSTGRES_USER":     []byte("secret-user"),
			"POSTGRES_PASSWORD": []byte("password"),
		}}

		creds, err := dbUserDeleteCredentials(dbusercr, dbcr, secret)
		require.NoError(t, err)
		assert.Equal(t, "test-database", creds.Name)
		assert.Equal(t, "secret-user", creds.Username)
	})

	t.Run("derives the username when the legacy Secret is missing", func(t *testing.T) {
		dbusercr := &kindav1beta1.DbUser{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "reader"},
		}

		creds, err := dbUserDeleteCredentials(dbusercr, dbcr, nil)
		require.NoError(t, err)
		assert.Equal(t, "test-reader", creds.Username)
	})

	t.Run("uses an existing username when the legacy Secret is missing", func(t *testing.T) {
		dbusercr := &kindav1beta1.DbUser{
			ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "reader"},
			Spec:       kindav1beta1.DbUserSpec{ExistingUser: "existing-reader"},
		}

		creds, err := dbUserDeleteCredentials(dbusercr, dbcr, nil)
		require.NoError(t, err)
		assert.Equal(t, "existing-reader", creds.Username)
	})
}

func TestUnitDbUserDeleteWithoutDatabaseReleasesFinalizer(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, kindav1beta1.AddToScheme(scheme))
	now := metav1.Now()
	dbusercr := &kindav1beta1.DbUser{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:         "test",
			Name:              "reader",
			Finalizers:        []string{"dbuser.reader"},
			DeletionTimestamp: &now,
		},
		Spec: kindav1beta1.DbUserSpec{DatabaseRef: "gone", SecretName: "reader-creds"},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dbusercr).WithStatusSubresource(dbusercr).Build()
	r := &DbUserReconciler{Client: cli, Scheme: scheme, Recorder: events.NewFakeRecorder(10)}

	_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "reader"}})
	require.NoError(t, err)

	err = cli.Get(context.TODO(), types.NamespacedName{Namespace: "test", Name: "reader"}, &kindav1beta1.DbUser{})
	assert.True(t, k8serrors.IsNotFound(err), "DbUser must be released once its Database is gone, got %v", err)
}

func TestUnitConfigureDbUserMapsSchemaAndClickhouseRBAC(t *testing.T) {
	dbusercr := &kindav1beta1.DbUser{
		Spec: kindav1beta1.DbUserSpec{
			Schema:     "app",
			SearchPath: []string{"app", "public"},
			Clickhouse: &kindav1beta1.ClickhouseUser{
				Settings:    map[string]string{"max_threads": "4"},
				HostRegexp:  ".*\\.svc$",
				Quota:       &kindav1beta1.ClickhouseQuota{IntervalSeconds: 60, MaxQueries: 10, MaxResultRows: 100, MaxExecutionTimeSeconds: 5},
				ExtraGrants: []kindav1beta1.ClickhouseGrant{{Privileges: "REMOTE", On: "*.*"}},
			},
		},
	}
	dbuser := &database.DatabaseUser{}

	configureDbUser(context.Background(), dbusercr, dbuser, database.Credentials{Username: "u", Password: "p"})

	assert.Equal(t, "app", dbuser.Schema)
	assert.Equal(t, []string{"app", "public"}, dbuser.SearchPath)
	assert.Equal(t, map[string]string{"max_threads": "4"}, dbuser.Settings)
	assert.Equal(t, ".*\\.svc$", dbuser.HostRegexp)
	assert.Equal(t, &database.Quota{IntervalSeconds: 60, MaxQueries: 10, MaxResultRows: 100, MaxExecutionTimeSeconds: 5}, dbuser.Quota)
	assert.Equal(t, []database.Grant{{Privileges: "REMOTE", On: "*.*"}}, dbuser.ExtraGrants)
}

func TestUnitDbUserAdminCredentials(t *testing.T) {
	instance := &kindav1.DbInstance{
		ObjectMeta: metav1.ObjectMeta{Name: "test-instance"},
		Spec: kindav1.DbInstanceSpec{
			Auth: &kindav1.DbInstanceAuth{
				Username: &kindav1.ValueSource{Value: ptr.To("admin")},
				Password: &kindav1.ValueSource{ValueFrom: &kindav1.ValueFrom{
					SecretKeyRef: &kindav1.SecretOrCMRef{
						Namespace: ptr.To("databases"),
						Name:      ptr.To("admin-creds"),
						Key:       ptr.To("password"),
					},
				}},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "databases", Name: "admin-creds"},
		Data:       map[string][]byte{"password": []byte("secret-password")},
	}

	t.Run("reads the credentials from the DbInstance auth", func(t *testing.T) {
		r := &DbUserReconciler{Client: fake.NewClientBuilder().WithObjects(secret.DeepCopy()).Build()}

		admin, err := r.getAdminCredentials(context.TODO(), instance)
		require.NoError(t, err)
		assert.Equal(t, "admin", admin.Username)
		assert.Equal(t, "secret-password", admin.Password)
	})

	t.Run("fails when the password Secret is missing", func(t *testing.T) {
		r := &DbUserReconciler{Client: fake.NewClientBuilder().Build()}

		_, err := r.getAdminCredentials(context.TODO(), instance)
		assert.Error(t, err)
	})
}
