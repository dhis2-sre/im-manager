package instance

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/dhis2-sre/im-manager/pkg/inttest"
	"github.com/dhis2-sre/im-manager/pkg/kube"
	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/dhis2-sre/im-manager/pkg/stack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assert the writes that take an instance's parameters leave out the consumed ones a client sends
// and log them once per request, since a client fills its forms from reads that return them.
func TestConsumedParametersAreIgnoredAndLogged(t *testing.T) {
	ctx := context.Background()
	db := inttest.SetupDB(t)
	group := model.Group{Name: "group-name", Namespace: "group-name", Hostname: "some-host"}
	user := &model.User{Email: "consumed-parameters@dhis2.org", Groups: []model.Group{group}}
	require.NoError(t, db.Create(user).Error)

	instanceRepository, err := NewRepository(db, "01234567890123456789012345678901")
	require.NoError(t, err)
	stackService := stack.NewService(stack.Stacks{
		"provider": {Name: "provider", Parameters: map[string]stack.StackParameter{"HOST": {DefaultValue: ptr("db.svc")}}},
		"consumer": {Name: "consumer", Parameters: map[string]stack.StackParameter{"HOST": {Consumed: true}}},
	})
	var logs bytes.Buffer
	service := NewService(slog.New(slog.NewTextHandler(&logs, nil)), instanceRepository, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))

	newInstance := func(name, stackName string, parameters model.DeploymentInstanceParameters) *model.DeploymentInstance {
		return &model.DeploymentInstance{Name: name, GroupName: group.Name, StackName: stackName, Parameters: parameters}
	}
	suppliedHost := func() model.DeploymentInstanceParameters {
		return model.DeploymentInstanceParameters{"HOST": {ParameterName: "HOST", Value: "supplied"}}
	}
	newDeployment := func(name string, instances ...*model.DeploymentInstance) *model.Deployment {
		return &model.Deployment{Name: name, GroupName: group.Name, UserID: user.ID, Instances: instances}
	}
	ignoredCount := func() int {
		return strings.Count(logs.String(), `msg="Ignored consumed parameters supplied by the user" stack=consumer parameters=[HOST]`)
	}

	t.Run("SaveDeploymentsLogsOnceForAllDeployments", func(t *testing.T) {
		logs.Reset()
		deployments := []*model.Deployment{
			newDeployment("bulk-1", newInstance("bulk-1", "consumer", suppliedHost()), newInstance("bulk-1", "provider", nil)),
			newDeployment("bulk-2", newInstance("bulk-2", "consumer", suppliedHost()), newInstance("bulk-2", "provider", nil)),
		}

		err := service.SaveDeployments(ctx, group.Name, deployments)

		require.NoError(t, err)
		for _, deployment := range deployments {
			stored, err := service.FindDeploymentById(ctx, deployment.ID)
			require.NoError(t, err)
			assert.Equal(t, "db.svc", findInstanceByStackName("consumer", stored).Parameters["HOST"].Value, "a consumer listed before its provider is stored with the provider's default")
		}
		assert.Equal(t, 1, ignoredCount())
	})

	t.Run("SaveInstanceAndUpdateInstanceParameters", func(t *testing.T) {
		deployment := newDeployment("single", newInstance("single", "provider", nil))
		require.NoError(t, service.SaveDeployments(ctx, group.Name, []*model.Deployment{deployment}))
		logs.Reset()

		consumer := newInstance("single", "consumer", suppliedHost())
		consumer.DeploymentID = deployment.ID
		err := service.SaveInstance(ctx, consumer)

		require.NoError(t, err)
		assert.Equal(t, "db.svc", consumer.Parameters["HOST"].Value)
		assert.Equal(t, 1, ignoredCount())

		updated, err := service.UpdateInstanceParameters(ctx, deployment.ID, consumer.ID, Parameters{"HOST": {Value: "supplied again"}}, nil)

		require.NoError(t, err)
		assert.Equal(t, "db.svc", updated.Parameters["HOST"].Value)
		assert.Equal(t, 2, ignoredCount())
	})
}
