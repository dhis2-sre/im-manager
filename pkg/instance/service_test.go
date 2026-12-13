package instance

import (
	"bytes"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/dhis2-sre/im-manager/internal/errdef"

	"github.com/dhis2-sre/im-manager/pkg/kube"
	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/dhis2-sre/im-manager/pkg/stack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRejectMissingRequiredParameters(t *testing.T) {
	s3Secret := &stack.Stack{
		Name: "storage",
		Parameters: map[string]stack.StackParameter{
			"STORAGE_TYPE": {Required: true},
			"S3_SECRET":    {Required: true, Group: "s3"},
		},
		ParameterGroups: []stack.ParameterGroup{{Name: "s3", When: &kube.Condition{Parameter: "STORAGE_TYPE", Equals: "s3"}}},
	}
	instanceWith := func(storageType, secret string) *model.DeploymentInstance {
		return &model.DeploymentInstance{Name: "instance", StackName: "storage", Parameters: model.DeploymentInstanceParameters{
			"STORAGE_TYPE": {ParameterName: "STORAGE_TYPE", Value: storageType},
			"S3_SECRET":    {ParameterName: "S3_SECRET", Value: secret},
		}}
	}

	t.Run("ABlankParameterOfAShownGroupIsRejected", func(t *testing.T) {
		err := rejectMissingRequiredParameters(instanceWith("s3", ""), s3Secret)

		require.ErrorContains(t, err, "missing required parameters: S3_SECRET")
		assert.True(t, errdef.IsBadRequest(err))
	})

	t.Run("ABlankParameterOfAHiddenGroupIsAccepted", func(t *testing.T) {
		require.NoError(t, rejectMissingRequiredParameters(instanceWith("minio", ""), s3Secret))
	})

	t.Run("AnUngroupedParameterIsAlwaysRequired", func(t *testing.T) {
		require.ErrorContains(t, rejectMissingRequiredParameters(instanceWith("", "secret"), s3Secret), "missing required parameters: STORAGE_TYPE")
	})
}

func TestResolveParameters(t *testing.T) {
	t.Run("IgnoreConsumedParametersSuppliedByTheUser", func(t *testing.T) {
		stackService := stack.NewService(stack.Stacks{
			"provider": {Name: "provider", Parameters: map[string]stack.StackParameter{"HOST": {}}},
			"consumer": {Name: "consumer", Parameters: map[string]stack.StackParameter{"HOST": {Consumed: true}}},
		})
		var logs bytes.Buffer
		service := NewService(slog.New(slog.NewTextHandler(&logs, nil)), nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{StackName: "provider", Parameters: map[string]model.DeploymentInstanceParameter{"HOST": {ParameterName: "HOST", Value: "db.svc"}}},
				{StackName: "consumer", Parameters: map[string]model.DeploymentInstanceParameter{"HOST": {ParameterName: "HOST", Value: "user overwrite"}}},
			},
		}

		ignored, err := service.validateNewDeployment(deployment, map[string]*stack.Stack{})

		require.NoError(t, err)
		assert.Equal(t, "db.svc", deployment.Instances[1].Parameters["HOST"].Value, "the provider's value is what the consumer gets")
		assert.Equal(t, []string{"HOST"}, ignored["consumer"])
		assert.Empty(t, ignored["provider"])

		service.logIgnoredConsumedParameters(t.Context(), "consumer", []string{"PORT", "HOST", "HOST"})

		assert.Contains(t, logs.String(), `msg="Ignored consumed parameters supplied by the user" stack=consumer parameters="[HOST PORT]"`)
	})

	t.Run("RejectNonExistingParameter", func(t *testing.T) {
		s := stack.Stack{
			Name:       "name-a",
			Parameters: map[string]stack.StackParameter{},
		}
		stacks := stack.Stacks{
			"name-a": s,
		}
		stackService := stack.NewService(stacks)
		service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{
					StackName: "name-a",
					Parameters: map[string]model.DeploymentInstanceParameter{
						"parameter": {
							ParameterName: "parameter",
						},
					},
				},
			},
		}

		err := service.resolveParameters(deployment)

		require.ErrorContains(t, err, "parameter not found on stack: parameter")
	})

	t.Run("RejectLineBreaks", func(t *testing.T) {
		for _, value := range []string{"-Xmx1g\"\n- initContainers: []", "a\rb", "a\u2028b"} {
			stacks := stack.Stacks{
				"stack": {Name: "stack", Parameters: map[string]stack.StackParameter{"parameter": {}}},
			}
			service := NewService(nil, nil, nil, stack.NewService(stacks), nil, nil, "", kube.NewClients(slog.Default()))
			deployment := &model.Deployment{
				Instances: []*model.DeploymentInstance{
					{
						StackName: "stack",
						Parameters: map[string]model.DeploymentInstanceParameter{
							"parameter": {ParameterName: "parameter", Value: value},
						},
					},
				},
			}

			err := service.resolveParameters(deployment)

			require.ErrorContains(t, err, "validation failed for parameter parameter: must not contain line breaks")
		}
	})

	t.Run("AllowLineBreaksInMultilineParameter", func(t *testing.T) {
		stacks := stack.Stacks{
			"stack": {Name: "stack", Parameters: map[string]stack.StackParameter{"parameter": {Multiline: true}}},
		}
		service := NewService(nil, nil, nil, stack.NewService(stacks), nil, nil, "", kube.NewClients(slog.Default()))
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{
					StackName: "stack",
					Parameters: map[string]model.DeploymentInstanceParameter{
						"parameter": {ParameterName: "parameter", Value: "a = 1\nb = 2"},
					},
				},
			},
		}

		err := service.resolveParameters(deployment)

		require.NoError(t, err)
	})

	t.Run("ResolveParameters", func(t *testing.T) {
		defaultValue1 := "default value used"
		defaultValue2 := "default value not user"
		stackA := stack.Stack{
			Name: "stack-a",
			Parameters: map[string]stack.StackParameter{
				"parameter-a": {
					DefaultValue: &defaultValue1,
				},
				"parameter-b": {
					DefaultValue: &defaultValue2,
				},
				"parameter-c": {},
			},
		}
		stacks := stack.Stacks{
			"stack-a": stackA,
		}
		stackService := stack.NewService(stacks)
		service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{
					StackName: "stack-a",
					Parameters: map[string]model.DeploymentInstanceParameter{
						"parameter-b": {
							ParameterName: "parameter-b",
							Value:         "default value overwritten by user",
						},
						"parameter-c": {
							ParameterName: "parameter-c",
							Value:         "some value",
						},
					},
				},
			},
		}

		err := service.resolveParameters(deployment)

		require.NoError(t, err)
		want := []*model.DeploymentInstance{
			{
				StackName: "stack-a",
				Parameters: map[string]model.DeploymentInstanceParameter{
					"parameter-a": {
						ParameterName: "parameter-a",
						Value:         "default value used",
					},
					"parameter-b": {
						ParameterName: "parameter-b",
						Value:         "default value overwritten by user",
					},
					"parameter-c": {
						ParameterName: "parameter-c",
						Value:         "some value",
					},
				},
			},
		}
		assert.ElementsMatch(t, want, deployment.Instances)
	})

	t.Run("ParameterProviderNotInDeployment", func(t *testing.T) {
		stackA := stack.Stack{
			Name: "stack-a",
		}
		stackB := stack.Stack{
			Name: "stack-b",
			Parameters: map[string]stack.StackParameter{
				"parameter": {
					Consumed: true,
				},
			},
			Requires: []stack.Stack{stackA},
		}
		stacks := stack.Stacks{
			"stack-a": stackA,
			"stack-b": stackB,
		}
		stackService := stack.NewService(stacks)
		service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{
					Name:       "name-b",
					StackName:  "stack-b",
					Parameters: map[string]model.DeploymentInstanceParameter{},
				},
			},
		}

		err := service.resolveParameters(deployment)

		require.ErrorContains(t, err, `no instance provides parameter "parameter" consumed by "stack-b"`)
	})

	t.Run("ResolveParameterUsingProvider", func(t *testing.T) {
		stackA := stack.Stack{
			Name: "stack-a",
			ParameterProviders: stack.ParameterProviders{
				"provider-parameter": stack.ParameterProviderFunc(func(instance model.DeploymentInstance) (string, error) {
					return fmt.Sprintf("%s-%s", instance.Name, instance.GroupName), nil
				}),
			},
		}
		stackB := stack.Stack{
			Name: "stack-b",
			Parameters: map[string]stack.StackParameter{
				"provider-parameter": {
					Consumed: true,
				},
			},
			Requires: []stack.Stack{stackA},
		}
		stacks := stack.Stacks{
			"stack-a": stackA,
			"stack-b": stackB,
		}
		stackService := stack.NewService(stacks)
		service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{
					Name:       "name-a",
					GroupName:  "group-a",
					StackName:  "stack-a",
					Parameters: map[string]model.DeploymentInstanceParameter{},
				},
				{
					StackName:  "stack-b",
					Parameters: map[string]model.DeploymentInstanceParameter{},
				},
			},
		}

		err := service.resolveParameters(deployment)

		require.NoError(t, err)
		want := []*model.DeploymentInstance{
			{
				Name:       "name-a",
				GroupName:  "group-a",
				StackName:  "stack-a",
				Parameters: map[string]model.DeploymentInstanceParameter{},
			},
			{
				StackName: "stack-b",
				Parameters: map[string]model.DeploymentInstanceParameter{
					"provider-parameter": {
						ParameterName: "provider-parameter",
						Value:         "name-a-group-a",
					},
				},
			},
		}
		assert.ElementsMatch(t, want, deployment.Instances)
	})
}

func TestProviderBasedRequirements(t *testing.T) {
	consumer := stack.Stack{
		Name: "consumer",
		Parameters: map[string]stack.StackParameter{
			"HOST": {Consumed: true},
		},
	}
	provider := stack.Stack{
		Name: "provider",
		Parameters: map[string]stack.StackParameter{
			"HOST": {},
		},
	}
	otherProvider := stack.Stack{
		Name: "other-provider",
		Parameters: map[string]stack.StackParameter{
			"HOST": {},
		},
	}

	t.Run("ResolvedFromAnyProvidingStack", func(t *testing.T) {
		stackService := stack.NewService(stack.Stacks{"consumer": consumer, "provider": provider})
		service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{StackName: "provider", Parameters: map[string]model.DeploymentInstanceParameter{"HOST": {ParameterName: "HOST", Value: "db.svc"}}},
				{StackName: "consumer", Parameters: map[string]model.DeploymentInstanceParameter{}},
			},
		}

		_, err := service.validateNoCycles(deployment.Instances)
		require.NoError(t, err)
		err = service.resolveParameters(deployment)
		require.NoError(t, err)
		assert.Equal(t, "db.svc", deployment.Instances[1].Parameters["HOST"].Value)
	})

	t.Run("ANewDeploymentResolvesTheDefaultOfAProviderListedAfterTheConsumer", func(t *testing.T) {
		defaulted := stack.Stack{
			Name:       "provider",
			Parameters: map[string]stack.StackParameter{"HOST": {DefaultValue: ptr("db.svc")}},
		}
		stackService := stack.NewService(stack.Stacks{"consumer": consumer, "provider": defaulted})
		service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{StackName: "consumer", Parameters: map[string]model.DeploymentInstanceParameter{}},
				{StackName: "provider", Parameters: map[string]model.DeploymentInstanceParameter{}},
			},
		}

		_, err := service.validateNewDeployment(deployment, map[string]*stack.Stack{})

		require.NoError(t, err)
		assert.Equal(t, "db.svc", deployment.Instances[0].Parameters["HOST"].Value)
		assert.Equal(t, []string{"consumer", "provider"}, stackNames(deployment.Instances), "the instances keep the order they were given in")
	})

	t.Run("MissingProvider", func(t *testing.T) {
		stackService := stack.NewService(stack.Stacks{"consumer": consumer})
		service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		instances := []*model.DeploymentInstance{
			{StackName: "consumer", Parameters: map[string]model.DeploymentInstanceParameter{}},
		}

		_, err := service.validateNoCycles(instances)

		require.ErrorContains(t, err, `no instance provides parameter "HOST" consumed by "consumer"`)
	})

	t.Run("AmbiguousProviders", func(t *testing.T) {
		stackService := stack.NewService(stack.Stacks{"consumer": consumer, "provider": provider, "other-provider": otherProvider})
		service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))
		instances := []*model.DeploymentInstance{
			{StackName: "provider", Parameters: map[string]model.DeploymentInstanceParameter{}},
			{StackName: "other-provider", Parameters: map[string]model.DeploymentInstanceParameter{}},
			{StackName: "consumer", Parameters: map[string]model.DeploymentInstanceParameter{}},
		}

		_, err := service.validateNoCycles(instances)

		require.ErrorContains(t, err, `provided by both`)
	})

	t.Run("PgAdminComposesWithDhis2V2", func(t *testing.T) {
		stacks, err := stack.New(stack.All...)
		require.NoError(t, err)
		service := NewService(nil, nil, nil, stack.NewService(stacks), nil, nil, "", kube.NewClients(slog.Default()))
		group := &model.Group{Name: "group", Namespace: "namespace"}
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{Name: "core", StackName: "dhis2-v2", GroupName: "group", Group: group, Parameters: map[string]model.DeploymentInstanceParameter{}},
				{Name: "admin", StackName: "pgadmin", GroupName: "group", Group: group, Parameters: map[string]model.DeploymentInstanceParameter{}},
			},
		}

		_, err = service.validateNoCycles(deployment.Instances)
		require.NoError(t, err)
		err = service.resolveParameters(deployment)
		require.NoError(t, err)

		pgadmin := deployment.Instances[1]
		assert.Contains(t, pgadmin.Parameters["DATABASE_HOSTNAME"].Value, "-dhis2-postgresql-rw.namespace.svc")
		assert.NotEmpty(t, pgadmin.Parameters["DATABASE_NAME"].Value)
		assert.NotEmpty(t, pgadmin.Parameters["DATABASE_USERNAME"].Value)
	})

	t.Run("PgAdminComposesWithDhis2DB", func(t *testing.T) {
		stacks, err := stack.New(stack.All...)
		require.NoError(t, err)
		service := NewService(nil, nil, nil, stack.NewService(stacks), nil, nil, "", kube.NewClients(slog.Default()))
		group := &model.Group{Name: "group", Namespace: "namespace"}
		deployment := &model.Deployment{
			Instances: []*model.DeploymentInstance{
				{Name: "db", StackName: "dhis2-v2", GroupName: "group", Group: group, Parameters: map[string]model.DeploymentInstanceParameter{}},
				{Name: "admin", StackName: "pgadmin", GroupName: "group", Group: group, Parameters: map[string]model.DeploymentInstanceParameter{}},
			},
		}

		_, err = service.validateNoCycles(deployment.Instances)
		require.NoError(t, err)
		err = service.resolveParameters(deployment)
		require.NoError(t, err)

		pgadmin := deployment.Instances[1]
		assert.NotEmpty(t, pgadmin.Parameters["DATABASE_HOSTNAME"].Value)
	})
}

func TestRejectImmutableParameters(t *testing.T) {
	stackService := stack.NewService(stack.Stacks{
		"stack": {
			Name: "stack",
			Parameters: map[string]stack.StackParameter{
				"IMMUTABLE": {ImmutableReason: "it is seeded once"},
				"MUTABLE":   {},
			},
		},
	})
	service := NewService(nil, nil, nil, stackService, nil, nil, "", kube.NewClients(slog.Default()))

	deployed := time.Now()
	instanceWith := func(deployedAt *time.Time) *model.DeploymentInstance {
		return &model.DeploymentInstance{
			StackName:  "stack",
			DeployedAt: deployedAt,
			Parameters: map[string]model.DeploymentInstanceParameter{
				"IMMUTABLE": {ParameterName: "IMMUTABLE", Value: "stored"},
			},
		}
	}

	t.Run("RejectsAChangeOnceDeployed", func(t *testing.T) {
		err := service.rejectImmutableParameters(instanceWith(&deployed), Parameters{"IMMUTABLE": {Value: "new"}})

		require.ErrorContains(t, err, "IMMUTABLE can't be changed once the instance has been deployed: it is seeded once")
		assert.True(t, errdef.IsBadRequest(err))
	})

	t.Run("AllowsTheStoredValueToBeResubmitted", func(t *testing.T) {
		err := service.rejectImmutableParameters(instanceWith(&deployed), Parameters{"IMMUTABLE": {Value: "stored"}})

		require.NoError(t, err)
	})

	t.Run("AllowsAChangeBeforeTheFirstDeploy", func(t *testing.T) {
		err := service.rejectImmutableParameters(instanceWith(nil), Parameters{"IMMUTABLE": {Value: "new"}})

		require.NoError(t, err)
	})

	t.Run("IgnoresMutableParameters", func(t *testing.T) {
		err := service.rejectImmutableParameters(instanceWith(&deployed), Parameters{"MUTABLE": {Value: "new"}})

		require.NoError(t, err)
	})
}

func TestValidateParametersRejectsASwitchThatIsNotTrueOrFalse(t *testing.T) {
	parameters := model.DeploymentInstanceParameters{"ALLOW_SUSPEND": {ParameterName: "ALLOW_SUSPEND", Value: "True"}}

	err := validateParameters(parameters, &stack.DHIS2V2)

	require.ErrorContains(t, err, `validation failed for parameter ALLOW_SUSPEND: "True" is not valid, only "true", "false" are allowed`)
}
