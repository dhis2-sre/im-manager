package instance

import (
	"fmt"

	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/dhis2-sre/im-manager/pkg/stack"
	"github.com/gin-gonic/gin/binding"
	"github.com/go-playground/validator/v10"
)

// cnpgMaxClusterNameLength is the longest name CloudNativePG accepts for a cluster. Its webhook
// refuses anything longer, so the deploy that creates the cluster fails.
const cnpgMaxClusterNameLength = 50

// longestClusterSuffix follows the instance name in the name of the longest cluster a stack creates,
// today the dhis2-v2 database <name>-<groupID>-dhis2-postgresql. It is the tightest of the limits on
// names derived from an instance name: every other resource name, label value and helm release name
// a stack derives leaves more room under its own limit. It is read from the stack definitions, so a
// stack that gains a longer cluster lowers the limit without a change here.
var longestClusterSuffix = clusterSuffix(stack.All)

// clusterSuffix returns the longest text the given stacks append to an instance name to name a
// CloudNativePG cluster.
func clusterSuffix(stacks []stack.Stack) string {
	longest := ""
	for _, definition := range stacks {
		for _, component := range definition.Components {
			cluster, ok := component.(stack.CNPGPostgresComponent)
			if !ok {
				continue
			}
			if suffix := fmt.Sprintf(cluster.ClusterPattern, ""); len(suffix) > len(longest) {
				longest = suffix
			}
		}
	}
	return longest
}

// maxDeploymentNameLength is the longest name a deployment in the group can have and still deploy.
// The stacks derive their resource names from the instance name, which carries the group's id, so
// a group with a longer id leaves less room for the name.
func maxDeploymentNameLength(group *model.Group) int {
	return cnpgMaxClusterNameLength - len(longestClusterSuffix) - len(instanceName(&model.DeploymentInstance{}, group))
}

// maxBulkPrefixLength is the longest prefix a bulk deploy of count deployments can have in the
// group, since the longest name it creates is prefix-count.
func maxBulkPrefixLength(group *model.Group, count uint) int {
	return maxDeploymentNameLength(group) - len(fmt.Sprintf("-%d", count))
}

// maxPresetNameLength is the longest name a preset in the group can have. A client names the
// deployments it makes from a preset after it, so the name leaves room for prefix-MaxBulkDeployments.
func maxPresetNameLength(group *model.Group) int {
	return maxBulkPrefixLength(group, MaxBulkDeployments)
}

// deploymentNameReason says why the name can't be given to a new deployment in the group, or
// returns an empty string when it can. Existing deployments are not held to it, since they were
// named before the limit was enforced.
func deploymentNameReason(name string, group *model.Group) string {
	if maxLength := maxDeploymentNameLength(group); len(name) > maxLength {
		return fmt.Sprintf("name must be at most %d characters in group %q", maxLength, group.Name)
	}
	return dnsLabelReason(name)
}

// presetNameReason says why the name can't be given to a preset in the group, or returns an empty
// string when it can. Existing presets are not held to it until they are renamed or moved.
func presetNameReason(name string, group *model.Group) string {
	if maxLength := maxPresetNameLength(group); len(name) > maxLength {
		return fmt.Sprintf("name must be at most %d characters in group %q, so the deployments made from it can be numbered", maxLength, group.Name)
	}
	return dnsLabelReason(name)
}

func dnsLabelReason(name string) string {
	if validate, ok := binding.Validator.Engine().(*validator.Validate); ok && validate.Var(name, "dns_rfc1035_label") != nil {
		return "name must consist of lowercase letters, digits and '-', start with a letter and end with a letter or digit"
	}
	return ""
}
