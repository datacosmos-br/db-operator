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
	"errors"
	"testing"

	kindav1beta1 "github.com/db-operator/db-operator/v2/api/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestUnitDatabaseReconcileReturnsStatusUpdateFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, kindav1beta1.AddToScheme(scheme))
	dbcr := &kindav1beta1.Database{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "db"}}
	updateErr := errors.New("status update refused")
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dbcr).WithStatusSubresource(dbcr).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return updateErr
			},
		}).Build()
	r := &DatabaseReconciler{Client: cli, Scheme: scheme, Recorder: events.NewFakeRecorder(10)}

	_, err := r.Reconcile(context.TODO(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "db"}})

	assert.ErrorIs(t, err, updateErr, "a failed status update must reach the controller, not only the log")
}
