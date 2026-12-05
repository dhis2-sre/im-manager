package instance

import (
	"strings"
	"testing"

	"github.com/dhis2-sre/im-manager/pkg/kube"
	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/dhis2-sre/im-manager/pkg/stack"
	"github.com/stretchr/testify/assert"
)

func TestMaxDeploymentNameLength(t *testing.T) {
	t.Run("LeavesRoomForTheGroupIdAndTheLongestClusterSuffix", func(t *testing.T) {
		assert.Equal(t, 31, maxDeploymentNameLength(&model.Group{ID: 1}))
		assert.Equal(t, 30, maxDeploymentNameLength(&model.Group{ID: 42}))
		assert.Equal(t, 28, maxDeploymentNameLength(&model.Group{ID: 1000}))
	})

	t.Run("TakesTheClusterSuffixFromTheStacks", func(t *testing.T) {
		assert.Equal(t, "-dhis2-postgresql", longestClusterSuffix)
	})

	t.Run("PicksTheLongestClusterSuffix", func(t *testing.T) {
		stacks := []stack.Stack{
			{Name: "short", Components: []kube.Component{stack.CNPGPostgresComponent{ClusterPattern: "%s-db"}}},
			{Name: "none"},
			{Name: "long", Components: []kube.Component{stack.CNPGPostgresComponent{ClusterPattern: "%s-a-much-longer-db"}}},
		}

		assert.Equal(t, "-a-much-longer-db", clusterSuffix(stacks))
	})
}

func TestMaxBulkPrefixLength(t *testing.T) {
	group := &model.Group{ID: 1}

	assert.Equal(t, 29, maxBulkPrefixLength(group, 1), "prefix-1 leaves 29 of 31")
	assert.Equal(t, 29, maxBulkPrefixLength(group, 9))
	assert.Equal(t, 28, maxBulkPrefixLength(group, 10), "prefix-10 needs one more digit")
	assert.Equal(t, 28, maxBulkPrefixLength(group, 50))
	assert.Empty(t, deploymentNameReason(strings.Repeat("a", maxBulkPrefixLength(group, 10))+"-10", group), "the longest prefix makes a valid longest name")
}

func TestPresetNameReason(t *testing.T) {
	group := &model.Group{ID: 1, Name: "group"}

	assert.Equal(t, 28, maxPresetNameLength(group), "room for prefix-50 within 31")
	assert.Empty(t, presetNameReason(strings.Repeat("a", 28), group))
	assert.Equal(t, `name must be at most 28 characters in group "group", so the deployments made from it can be numbered`, presetNameReason(strings.Repeat("a", 29), group))
	assert.Contains(t, presetNameReason("Not_Valid", group), "lowercase letters")
	assert.Empty(t, deploymentNameReason(strings.Repeat("a", 28)+"-50", group), "every deployment numbered after the longest preset name is valid")
}

func TestRenamedPresetNameReason(t *testing.T) {
	group := &model.Group{ID: 1, Name: "group"}
	otherGroup := &model.Group{ID: 2, Name: "other"}
	named := func(name string) *model.Deployment {
		return &model.Deployment{Name: name, GroupName: group.Name, Group: group, Preset: true}
	}
	longName := strings.Repeat("a", 40)

	assert.Empty(t, renamedPresetNameReason(named(longName), PresetEdit{}), "a preset named before the limit can still be edited")
	assert.Empty(t, renamedPresetNameReason(named(longName), PresetEdit{Name: &longName}), "sending back the unchanged name renames nothing")
	assert.NotEmpty(t, renamedPresetNameReason(named("short"), PresetEdit{Name: &longName}))
	assert.NotEmpty(t, renamedPresetNameReason(named(longName), PresetEdit{Group: otherGroup}), "moving the preset holds its name to the limit of the new group")
	assert.Empty(t, renamedPresetNameReason(named("short"), PresetEdit{Group: otherGroup}))
}

func TestDeploymentNameReason(t *testing.T) {
	group := &model.Group{ID: 1, Name: "group"}

	t.Run("AcceptsANameOfTheLongestLength", func(t *testing.T) {
		assert.Empty(t, deploymentNameReason(strings.Repeat("a", 31), group))
	})

	t.Run("RejectsALongerNameWithTheLimitOfTheGroup", func(t *testing.T) {
		assert.Equal(t, `name must be at most 31 characters in group "group"`, deploymentNameReason(strings.Repeat("a", 32), group))
	})

	t.Run("RejectsANameThatIsNotADNSLabel", func(t *testing.T) {
		assert.Contains(t, deploymentNameReason("Not_Valid", group), "lowercase letters")
		assert.Contains(t, deploymentNameReason("ends-with-", group), "lowercase letters")
	})
}
