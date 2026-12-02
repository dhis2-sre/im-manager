package instance

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/dhis2-sre/im-manager/internal/errdef"
	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/dhis2-sre/im-manager/pkg/stack"
)

// Edit is a diff against a deployment rather than a snapshot of it: a nil field and an absent stack
// or parameter all mean unchanged. That is the only contract under which a client can send back a
// form it rendered, since reads replace sensitive values with ***.
type Edit struct {
	Description *string
	TTL         *uint
	// Instances are keyed by stack name. A deployment holds at most one instance per stack, and it
	// is the only key that can name a companion that does not exist yet.
	Instances map[string]InstanceEdit
}

// InstanceEdit is the change requested for the instance of one stack.
type InstanceEdit struct {
	Parameters Parameters
	Public     *bool
}

// DeploymentChanges is what an Edit resolved to: the deployment as it now stands, and the cluster
// work that is left.
type DeploymentChanges struct {
	Deployment *model.Deployment
	// Redeploy are the instances whose parameters changed plus the companions the edit added, in
	// deploy order. An instance the edit left alone is not in here, so editing pgAdmin does not roll
	// DHIS 2 core.
	Redeploy []*model.DeploymentInstance
	// Save are the instances whose stored state the edit changed, the ones in Redeploy and also those
	// it changed without touching what they render, such as the host of a companion switched on or
	// off, or an instance made public.
	Save []*model.DeploymentInstance
	// Destroy are the companions whose gating parameter went false. Their rows outlive the edit
	// because destroying them needs the parameters they hold; the caller deletes them once the
	// cluster is rid of them.
	Destroy []*model.DeploymentInstance
}

// EditDeployment applies an edit to a deployment and returns the cluster work it implies. The edit is
// resolved and validated in full before anything is written, so a rejected edit changes neither the
// database nor the cluster.
func (s Service) EditDeployment(ctx context.Context, deploymentId uint, edit Edit) (*DeploymentChanges, error) {
	deployment, err := s.FindDecryptedDeploymentById(ctx, deploymentId)
	if err != nil {
		return nil, err
	}

	return s.saveEdit(ctx, deployment, edit)
}

// saveEdit plans an edit to the decrypted deployment and writes what it changes.
func (s Service) saveEdit(ctx context.Context, deployment *model.Deployment, edit Edit) (*DeploymentChanges, error) {
	changes, err := s.planEdit(deployment, edit)
	if err != nil {
		return nil, err
	}
	s.logIgnoredConsumedEdits(ctx, edit.Instances)

	if err := s.instanceRepository.SaveDeploymentDetails(ctx, deployment); err != nil {
		return nil, err
	}

	// Saving encrypts an instance's sensitive parameters in place, so it is the last thing done with
	// one here and the cluster work reloads its own decrypted copy.
	for _, deploymentInstance := range changes.Save {
		deploymentStack, err := s.stackService.Find(deploymentInstance.StackName)
		if err != nil {
			return nil, err
		}
		if err := s.instanceRepository.SaveInstance(ctx, deploymentInstance, deploymentStack); err != nil {
			return nil, err
		}
	}

	return changes, nil
}

// planEdit resolves an edit against the deployment it is given, leaving the deployment holding the
// state the edit asks for and returning what that means for the cluster. It touches neither the
// database nor the cluster.
//
// A TTL, description or public change resolves to no cluster work at all. The inspector reads the
// TTL out of the database and the public flag only decides whether an instance is listed publicly,
// so neither is worth rolling DHIS 2 core for.
func (s Service) planEdit(deployment *model.Deployment, edit Edit) (*DeploymentChanges, error) {
	before := s.resolvedParameterValues(deployment)
	stored, err := s.storedStates(deployment.Instances)
	if err != nil {
		return nil, err
	}

	added, destroy, err := s.applyEdits(deployment, edit.Instances)
	if err != nil {
		return nil, err
	}

	target := &model.Deployment{ID: deployment.ID, Name: deployment.Name, GroupName: deployment.GroupName, Group: deployment.Group}
	target.Instances = instancesAfterEdits(deployment.Instances, added, destroy)

	order, err := s.DeploymentOrder(target)
	if err != nil {
		return nil, errdef.NewBadRequest("failed to validate the edited deployment: %v", err)
	}
	target.Instances = order

	if err := s.resolveParameters(target); err != nil {
		return nil, errdef.NewBadRequest("failed to resolve parameters: %v", err)
	}

	if edit.Description != nil {
		deployment.Description = *edit.Description
	}
	if edit.TTL != nil {
		deployment.TTL = *edit.TTL
	}
	// The instances the edit leaves behind are what the caller answers with. The ones on their way
	// out are gone as far as a client is concerned; their rows only outlive the answer because
	// destroying them needs the parameters they hold.
	deployment.Instances = order

	changes := &DeploymentChanges{Deployment: deployment, Destroy: destroy}
	for _, deploymentInstance := range order {
		rendered, err := s.renderedParameterValues(deploymentInstance)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(added, deploymentInstance) && maps.Equal(before[deploymentInstance.StackName], rendered) {
			continue
		}
		changes.Redeploy = append(changes.Redeploy, deploymentInstance)
	}

	for _, deploymentInstance := range changes.Redeploy {
		instanceStack, err := s.stackService.Find(deploymentInstance.StackName)
		if err != nil {
			return nil, err
		}
		if err := rejectMissingRequiredParameters(deploymentInstance, instanceStack); err != nil {
			return nil, err
		}
	}

	for _, deploymentInstance := range order {
		state, exists := stored[deploymentInstance]
		if exists && !slices.Contains(changes.Redeploy, deploymentInstance) && state.equals(deploymentInstance) {
			continue
		}
		changes.Save = append(changes.Save, deploymentInstance)
	}

	return changes, nil
}

// applyEdits merges the edits into the deployment's instances and returns the companions they switch on and off, leaving the list of instances itself to the caller.
func (s Service) applyEdits(deployment *model.Deployment, edits map[string]InstanceEdit) (added, switchedOff []*model.DeploymentInstance, err error) {
	if err := s.rejectUnofferedStacks(deployment, edits); err != nil {
		return nil, nil, err
	}

	byStack := make(map[string]*model.DeploymentInstance, len(deployment.Instances))
	for _, deploymentInstance := range deployment.Instances {
		byStack[deploymentInstance.StackName] = deploymentInstance
	}
	if err := s.applyInstanceEdits(byStack, edits); err != nil {
		return nil, nil, err
	}

	return s.reconcileCompanions(deployment, edits)
}

// instancesAfterEdits returns the instances without the companions the edits switched off, followed by the ones they added.
func instancesAfterEdits(instances, added, switchedOff []*model.DeploymentInstance) []*model.DeploymentInstance {
	remaining := make([]*model.DeploymentInstance, 0, len(instances)+len(added))
	for _, deploymentInstance := range instances {
		if !slices.Contains(switchedOff, deploymentInstance) {
			remaining = append(remaining, deploymentInstance)
		}
	}
	return append(remaining, added...)
}

// rejectUnofferedStacks refuses edits for a stack the deployment neither holds nor offers as a companion.
func (s Service) rejectUnofferedStacks(deployment *model.Deployment, edits map[string]InstanceEdit) error {
	offered, err := s.offeredCompanions(deployment.Instances)
	if err != nil {
		return err
	}
	for stackName := range edits {
		if findInstanceByStackName(stackName, deployment) != nil {
			continue
		}
		if _, ok := offered[stackName]; ok {
			continue
		}
		return errdef.NewBadRequest("deployment %d has no instance of stack %q and none of its stacks offers it as a companion", deployment.ID, stackName)
	}
	return nil
}

// storedState is what the database holds for an instance before an edit is applied to it, with the
// stack defaults resolving fills in, so an instance stored before its stack gained a parameter is not
// saved by every edit.
type storedState struct {
	parameters map[string]string
	public     bool
}

func (s Service) storedStates(instances []*model.DeploymentInstance) (map[*model.DeploymentInstance]storedState, error) {
	states := make(map[*model.DeploymentInstance]storedState, len(instances))
	for _, deploymentInstance := range instances {
		instanceStack, err := s.stackService.Find(deploymentInstance.StackName)
		if err != nil {
			return nil, err
		}

		clone := *deploymentInstance
		clone.Parameters = maps.Clone(deploymentInstance.Parameters)
		addDefaultParameterValues(clone.Parameters, instanceStack)
		states[deploymentInstance] = storedState{parameters: parameterValues(&clone), public: deploymentInstance.Public}
	}
	return states, nil
}

func (state storedState) equals(instance *model.DeploymentInstance) bool {
	return state.public == instance.Public && maps.Equal(state.parameters, parameterValues(instance))
}

func parameterValues(instance *model.DeploymentInstance) map[string]string {
	values := make(map[string]string, len(instance.Parameters))
	for name, parameter := range instance.Parameters {
		values[name] = parameter.Value
	}
	return values
}

// applyInstanceEdits merges the requested parameters into the instances that already exist.
func (s Service) applyInstanceEdits(byStack map[string]*model.DeploymentInstance, edits map[string]InstanceEdit) error {
	for stackName, deploymentInstance := range byStack {
		edit, ok := edits[stackName]
		if !ok {
			continue
		}

		instanceStack, err := s.stackService.Find(stackName)
		if err != nil {
			return err
		}
		parameters, _ := withoutConsumedParameters(edit.Parameters, instanceStack)

		if err := s.rejectImmutableParameters(deploymentInstance, parameters); err != nil {
			return err
		}

		for name, parameter := range parameters {
			deploymentInstance.Parameters[name] = model.DeploymentInstanceParameter{ParameterName: name, Value: parameter.Value}
		}

		if edit.Public != nil {
			deploymentInstance.Public = *edit.Public
		}
	}
	return nil
}

// reconcileCompanions derives which companions belong to the deployment from the parameters the edit
// leaves its instances with. The gating parameter is the gesture: a client turns pgAdmin on by
// setting ENABLE_PGADMIN, exactly as the deploy form does, rather than by adding an instance itself.
func (s Service) reconcileCompanions(deployment *model.Deployment, edits map[string]InstanceEdit) (added, destroy []*model.DeploymentInstance, err error) {
	byStack := make(map[string]*model.DeploymentInstance, len(deployment.Instances))
	for _, deploymentInstance := range deployment.Instances {
		byStack[deploymentInstance.StackName] = deploymentInstance
	}

	for _, host := range slices.Clone(deployment.Instances) {
		hostStack, err := s.stackService.Find(host.StackName)
		if err != nil {
			return nil, nil, err
		}

		for _, companion := range hostStack.Companions {
			existing, exists := byStack[companion.Stack.Name]

			switch {
			case companion.When.Matches(host.Parameters) && !exists:
				deploymentInstance, err := s.newCompanionInstance(deployment, host, companion.Stack.Name, edits[companion.Stack.Name])
				if err != nil {
					return nil, nil, err
				}
				byStack[companion.Stack.Name] = deploymentInstance
				added = append(added, deploymentInstance)
			case !companion.When.Matches(host.Parameters) && exists:
				destroy = append(destroy, existing)
			}
		}
	}

	return added, destroy, nil
}

func (s Service) newCompanionInstance(deployment *model.Deployment, host *model.DeploymentInstance, stackName string, edit InstanceEdit) (*model.DeploymentInstance, error) {
	companionStack, err := s.stackService.Find(stackName)
	if err != nil {
		return nil, err
	}

	supplied, _ := withoutConsumedParameters(edit.Parameters, companionStack)
	parameters := make(model.DeploymentInstanceParameters, len(supplied))
	for name, parameter := range supplied {
		parameters[name] = model.DeploymentInstanceParameter{ParameterName: name, Value: parameter.Value}
	}

	companion := &model.DeploymentInstance{
		DeploymentID: deployment.ID,
		Name:         deployment.Name,
		Group:        host.Group,
		GroupName:    deployment.GroupName,
		StackName:    stackName,
		Parameters:   parameters,
	}
	if edit.Public != nil {
		companion.Public = *edit.Public
	}
	return companion, nil
}

// logIgnoredConsumedEdits records the consumed parameters the edits supplied, which applying them left out.
// It is called once an edit has been planned, which refuses a stack that is not known.
func (s Service) logIgnoredConsumedEdits(ctx context.Context, edits map[string]InstanceEdit) {
	for stackName, edit := range edits {
		editedStack, err := s.stackService.Find(stackName)
		if err != nil {
			continue
		}
		_, ignored := withoutConsumedParameters(edit.Parameters, editedStack)
		s.logIgnoredConsumedParameters(ctx, stackName, ignored)
	}
}

// offeredCompanions names every stack the deployment's instances offer as a companion, whether or
// not its condition currently holds, so an edit may carry parameters for one it is turning on.
func (s Service) offeredCompanions(instances []*model.DeploymentInstance) (map[string]stack.Stack, error) {
	offered := map[string]stack.Stack{}
	for _, deploymentInstance := range instances {
		deploymentStack, err := s.stackService.Find(deploymentInstance.StackName)
		if err != nil {
			return nil, err
		}
		for _, companion := range deploymentStack.Companions {
			offered[companion.Stack.Name] = companion.Stack
		}
	}
	return offered, nil
}

// resolvedParameterValues is what the deployment's instances render with today, per stack. An
// instance renders with its whole resolved set rather than with the values a request names, so an
// instance that only consumes a parameter another instance changed is redeployed too. Resolving a
// deployment stored before its stacks moved on can fail, in which case the caller sees no values for
// it and redeploys everything, the safe reading of a state we cannot reason about.
func (s Service) resolvedParameterValues(deployment *model.Deployment) map[string]map[string]string {
	snapshot := &model.Deployment{ID: deployment.ID, Name: deployment.Name, GroupName: deployment.GroupName, Group: deployment.Group}
	for _, deploymentInstance := range deployment.Instances {
		clone := *deploymentInstance
		clone.Parameters = maps.Clone(deploymentInstance.Parameters)
		snapshot.Instances = append(snapshot.Instances, &clone)
	}

	if err := s.resolveParameters(snapshot); err != nil {
		return nil
	}

	values := make(map[string]map[string]string, len(snapshot.Instances))
	for _, deploymentInstance := range snapshot.Instances {
		rendered, err := s.renderedParameterValues(deploymentInstance)
		if err != nil {
			return nil
		}
		values[deploymentInstance.StackName] = rendered
	}
	return values
}

// renderedParameterValues is what the instance's release is built from, which is every parameter its
// stack's template reads. The ones it does not read are left out so that flipping the switch which
// adds a companion does not roll the host that carries the switch.
func (s Service) renderedParameterValues(instance *model.DeploymentInstance) (map[string]string, error) {
	instanceStack, err := s.stackService.Find(instance.StackName)
	if err != nil {
		return nil, err
	}

	values := make(map[string]string, len(instance.Parameters))
	for name, parameter := range instance.Parameters {
		if instanceStack.Parameters[name].NotRendered {
			continue
		}
		values[name] = parameter.Value
	}
	return values, nil
}

// DeleteDestroyedInstance removes the row of an instance the cluster is already rid of.
func (s Service) DeleteDestroyedInstance(ctx context.Context, instance *model.DeploymentInstance) error {
	if err := s.instanceRepository.DeleteDeploymentInstance(ctx, instance); err != nil {
		return fmt.Errorf("failed to delete instance %d: %v", instance.ID, err)
	}
	return nil
}
