package instance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/dhis2-sre/im-manager/pkg/storage"
	"golang.org/x/sync/errgroup"

	v1 "k8s.io/api/core/v1"

	"github.com/dhis2-sre/im-manager/internal/errdef"
	"github.com/dominikbraun/graph"

	"github.com/dhis2-sre/im-manager/pkg/kube"
	"github.com/dhis2-sre/im-manager/pkg/stack"

	"github.com/dhis2-sre/im-manager/pkg/model"
)

func NewService(logger *slog.Logger, instanceRepository *repository, groupService groupService, stackService stack.Service, helmfileService helmfile, s3Client *storage.S3Client, s3Bucket string, kubeClients *kube.Clients) *Service {
	return &Service{
		logger:             logger,
		instanceRepository: instanceRepository,
		groupService:       groupService,
		stackService:       stackService,
		helmfileService:    helmfileService,
		s3Client:           s3Client,
		s3Bucket:           s3Bucket,
		kubeClients:        kubeClients,
	}
}

type groupService interface {
	Find(ctx context.Context, name string) (*model.Group, error)
	FindByGroupNames(ctx context.Context, groupNames []string) ([]model.Group, error)
}

type helmfile interface {
	sync(ctx context.Context, token string, instance *model.DeploymentInstance, group *model.Group, ttl uint, extraEnv map[string]string) (*exec.Cmd, error)
	uninstall(ctx context.Context, instance *model.DeploymentInstance, group *model.Group) (*exec.Cmd, error)
}

type Service struct {
	logger             *slog.Logger
	instanceRepository *repository
	groupService       groupService
	stackService       stack.Service
	helmfileService    helmfile
	s3Client           *storage.S3Client
	s3Bucket           string
	kubeClients        *kube.Clients
}

// restoreFilestoreToS3 restores the given filestore backup into the instance's external
// S3 bucket, since external S3 has no pod to seed the way minio/filesystem do.
func (s Service) restoreFilestoreToS3(ctx context.Context, core *model.DeploymentInstance, filestore *model.Database) error {
	key := strings.TrimPrefix(filestore.Url, fmt.Sprintf("s3://%s/", s.s3Bucket))

	client, err := newExternalS3Client(core)
	if err != nil {
		return err
	}

	bucket := core.Parameters["S3_BUCKET"].Value
	if err := ensureBucket(ctx, client, bucket, core.Parameters["S3_REGION"].Value); err != nil {
		return err
	}

	restored, err := filestoreRestored(ctx, client, bucket)
	if err != nil {
		return err
	}
	if restored {
		s.logger.InfoContext(ctx, "Filestore already restored to external S3, skipping", "bucket", bucket)
		return nil
	}

	pr, pw := io.Pipe()
	// Use a dedicated context for the streaming errgroup; it is cancelled once
	// g.Wait returns, so the marker write below must use the outer detached ctx.
	g, streamCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := s.s3Client.Download(streamCtx, s.s3Bucket, key, pw, func(int64) {})
		pw.CloseWithError(err)
		return err
	})
	g.Go(func() error {
		err := restoreTarGzToBucket(streamCtx, client, bucket, pr)
		pr.CloseWithError(err)
		return err
	})
	if err := g.Wait(); err != nil {
		return fmt.Errorf("filestore restore failed: %v", err)
	}

	if err := markFilestoreRestored(ctx, client, bucket); err != nil {
		return err
	}

	s.logger.InfoContext(ctx, "Filestore restored to external S3", "bucket", bucket, "key", key)
	return nil
}

func (s Service) SaveDeployment(ctx context.Context, deployment *model.Deployment) error {
	return s.instanceRepository.SaveDeployment(ctx, deployment)
}

func (s Service) DeploymentNameExists(ctx context.Context, groupName, name string, preset bool) (bool, error) {
	return s.instanceRepository.DeploymentNameExists(ctx, groupName, name, preset)
}

func (s Service) TakenDeploymentNames(ctx context.Context, groupName string, names []string) ([]string, error) {
	return s.instanceRepository.TakenDeploymentNames(ctx, groupName, names)
}

// SaveDeployments validates the deployments' instances the way SaveInstance does and creates them all in one transaction.
func (s Service) SaveDeployments(ctx context.Context, groupName string, deployments []*model.Deployment) error {
	stacksByName := map[string]*stack.Stack{}
	ignored := map[string][]string{}
	for _, deployment := range deployments {
		ignoredOfDeployment, err := s.validateNewDeployment(deployment, stacksByName)
		if err != nil {
			return err
		}
		for stackName, names := range ignoredOfDeployment {
			ignored[stackName] = append(ignored[stackName], names...)
		}
	}
	for stackName, names := range ignored {
		s.logIgnoredConsumedParameters(ctx, stackName, names)
	}

	return s.instanceRepository.SaveDeployments(ctx, groupName, deployments, stacksByName)
}

// validateNewDeployment validates the instances of a deployment that is not saved yet, adds their stacks to stacksByName and returns the consumed parameters it left out by stack.
// A consumer takes the value its provider holds once the provider's defaults are filled in, so providers are resolved first whatever order the instances were given in, which the deployment keeps.
func (s Service) validateNewDeployment(deployment *model.Deployment, stacksByName map[string]*stack.Stack) (map[string][]string, error) {
	ignored := map[string][]string{}
	for _, instance := range deployment.Instances {
		stack, err := s.stackService.Find(instance.StackName)
		if err != nil {
			return nil, err
		}
		stacksByName[instance.StackName] = stack

		instance.Parameters, ignored[instance.StackName] = withoutConsumedParameters(instance.Parameters, stack)
	}

	deploymentGraph, err := s.validateNoCycles(deployment.Instances)
	if err != nil {
		return nil, errdef.NewBadRequest("failed to validate instance: %v", err)
	}

	providersFirst, err := deploymentOrder(deployment, deploymentGraph)
	if err != nil {
		return nil, errdef.NewBadRequest("failed to validate instance: %v", err)
	}
	if err := s.resolveParameters(&model.Deployment{Instances: providersFirst}); err != nil {
		return nil, errdef.NewBadRequest("failed to resolve parameters: %v", err)
	}

	for _, instance := range deployment.Instances {
		if err := rejectMissingRequiredParameters(instance, stacksByName[instance.StackName]); err != nil {
			return nil, err
		}
	}
	return ignored, nil
}

func (s Service) FindDeploymentById(ctx context.Context, id uint) (*model.Deployment, error) {
	return s.instanceRepository.FindDeploymentById(ctx, id, false)
}

func (s Service) FindDecryptedDeploymentById(ctx context.Context, id uint) (*model.Deployment, error) {
	deployment, err := s.FindDeploymentById(ctx, id)
	if err != nil {
		return nil, err
	}

	return s.decryptDeployment(deployment)
}

func (s Service) decryptDeployment(deployment *model.Deployment) (*model.Deployment, error) {
	var stacksByName = map[string]*stack.Stack{}
	for _, instance := range deployment.Instances {
		stack, err := s.stackService.Find(instance.StackName)
		if err != nil {
			return nil, err
		}
		stacksByName[instance.StackName] = stack
	}

	return s.instanceRepository.DecryptDeployment(deployment, stacksByName)
}

func (s Service) FindDeploymentInstanceById(ctx context.Context, id uint) (*model.DeploymentInstance, error) {
	return s.instanceRepository.FindDeploymentInstanceById(ctx, id)
}

func (s Service) FindDecryptedDeploymentInstanceById(ctx context.Context, id uint) (*model.DeploymentInstance, error) {
	deploymentInstance, err := s.instanceRepository.FindDeploymentInstanceById(ctx, id)
	if err != nil {
		return nil, err
	}
	stack, err := s.stackService.Find(deploymentInstance.StackName)
	if err != nil {
		return nil, err
	}
	return s.instanceRepository.DecryptDeploymentInstance(deploymentInstance, stack)
}

func (s Service) SaveInstance(ctx context.Context, instance *model.DeploymentInstance) error {
	stack, err := s.stackService.Find(instance.StackName)
	if err != nil {
		return err
	}

	var ignored []string
	instance.Parameters, ignored = withoutConsumedParameters(instance.Parameters, stack)
	s.logIgnoredConsumedParameters(ctx, stack.Name, ignored)

	deployment, err := s.FindDeploymentById(ctx, instance.DeploymentID)
	if err != nil {
		return err
	}

	decryptedDeployment, err := s.decryptDeployment(deployment)
	if err != nil {
		return err
	}

	decryptedDeployment.Instances = append(decryptedDeployment.Instances, instance)

	_, err = s.validateNoCycles(decryptedDeployment.Instances)
	if err != nil {
		return errdef.NewBadRequest("failed to validate instance: %v", err)
	}

	err = s.resolveParameters(decryptedDeployment)
	if err != nil {
		return errdef.NewBadRequest("failed to resolve parameters: %v", err)
	}

	if err := rejectMissingRequiredParameters(instance, stack); err != nil {
		return err
	}

	return s.instanceRepository.SaveInstance(ctx, instance, stack)
}

// withoutConsumedParameters leaves out the parameters the stack consumes from another instance and names them.
// Their values are always resolved from the instance providing them, and reads return them, so a client sending back what it read gets the same result as one leaving them out.
func withoutConsumedParameters[V any](parameters map[string]V, stack *stack.Stack) (kept map[string]V, ignored []string) {
	kept = make(map[string]V, len(parameters))
	for name, value := range parameters {
		if stack.Parameters[name].Consumed {
			ignored = append(ignored, name)
			continue
		}
		kept[name] = value
	}
	return kept, ignored
}

// logIgnoredConsumedParameters records the consumed parameters a write supplied for a stack, so a client that sends one expecting it to take effect can be traced.
func (s Service) logIgnoredConsumedParameters(ctx context.Context, stackName string, ignored []string) {
	if len(ignored) == 0 {
		return
	}
	slices.Sort(ignored)
	s.logger.InfoContext(ctx, "Ignored consumed parameters supplied by the user", "stack", stackName, "parameters", slices.Compact(ignored))
}

// rejectImmutableParameters refuses a change to a parameter the stack declares immutable, once the
// instance has been deployed. Submitting the value the instance already holds is not a change, so a
// client is free to send back everything it rendered.
func (s Service) rejectImmutableParameters(instance *model.DeploymentInstance, parameters Parameters) error {
	if instance.DeployedAt == nil {
		return nil
	}

	stack, err := s.stackService.Find(instance.StackName)
	if err != nil {
		return err
	}

	var errs []error
	for name, parameter := range parameters {
		reason := stack.Parameters[name].ImmutableReason
		if reason == "" {
			continue
		}
		if current, ok := instance.Parameters[name]; ok && current.Value == parameter.Value {
			continue
		}
		errs = append(errs, errdef.NewBadRequest("%s can't be changed once the instance has been deployed: %s", name, reason))
	}
	return errors.Join(errs...)
}

func (s Service) DeleteInstance(ctx context.Context, deploymentId, instanceId uint) error {
	deployment, err := s.FindDeploymentById(ctx, deploymentId)
	if err != nil {
		return err
	}

	index := slices.IndexFunc(deployment.Instances, func(instance *model.DeploymentInstance) bool {
		return instanceId == instance.ID
	})
	if index == -1 {
		return errdef.NewNotFound("instance %d not found in deployment %d", instanceId, deployment.ID)
	}
	instance := deployment.Instances[index]

	deployment.Instances = slices.DeleteFunc(deployment.Instances, func(instance *model.DeploymentInstance) bool {
		return instanceId == instance.ID
	})

	_, err = s.validateNoCycles(deployment.Instances)
	if err != nil {
		return errdef.NewBadRequest("failed to delete instance: %v", err)
	}

	err = s.DestroyInstance(ctx, instance)
	if err != nil {
		return fmt.Errorf("failed to destroy instance %d in deployment %d: %v", instanceId, deployment.ID, err)
	}

	return s.instanceRepository.DeleteDeploymentInstance(ctx, instance)
}

func (s Service) validateNoCycles(instances []*model.DeploymentInstance) (graph.Graph[string, *model.DeploymentInstance], error) {
	g := graph.New(func(instance *model.DeploymentInstance) string {
		return instance.StackName
	}, graph.Directed(), graph.PreventCycles())

	for _, instance := range instances {
		err := g.AddVertex(instance)
		if err != nil {
			if errors.Is(err, graph.ErrVertexAlreadyExists) {
				return nil, fmt.Errorf("failed adding instance for stack %q as one already exists", instance.StackName)
			}
			return nil, fmt.Errorf("failed adding instance %q: %v", instance.Name, err)
		}
	}

	for _, src := range instances {
		stack, err := s.stackService.Find(src.StackName)
		if err != nil {
			return nil, err
		}

		for _, instanceParameter := range src.Parameters {
			stackParameter := stack.Parameters[instanceParameter.ParameterName]
			if stackParameter.RequireCompanion != nil {
				companion, err := stackParameter.RequireCompanion.Require(instanceParameter)
				if err != nil {
					return nil, fmt.Errorf("failed to check companion for parameter %q: %v", instanceParameter.ParameterName, err)
				}
				if companion != nil {
					companionStackName := companion.Name
					err := g.AddEdge(src.StackName, companionStackName)
					// TODO: Fix error messages so they're unique and not the same as for required stacks
					if err != nil {
						if errors.Is(err, graph.ErrEdgeAlreadyExists) {
							return nil, fmt.Errorf("instance %q requires %q more than once", src.Name, companionStackName)
						} else if errors.Is(err, graph.ErrEdgeCreatesCycle) {
							return nil, fmt.Errorf("link from instance %q to stack %q creates a cycle", src.Name, companionStackName)
						} else if errors.Is(err, graph.ErrVertexNotFound) {
							return nil, fmt.Errorf("%q is required by %q", companionStackName, src.StackName)
						}
						return nil, fmt.Errorf("failed linking instance %q with instance %q: %v", src.Name, companionStackName, err)
					}
				}
			}
		}

		for name, stackParameter := range stack.Parameters {
			if !stackParameter.Consumed {
				continue
			}
			provider, _, err := s.findParameterProvider(instances, src, name)
			if err != nil {
				return nil, err
			}
			err = g.AddEdge(src.StackName, provider.StackName)
			if err != nil {
				if errors.Is(err, graph.ErrEdgeAlreadyExists) {
					continue
				} else if errors.Is(err, graph.ErrEdgeCreatesCycle) {
					return nil, fmt.Errorf("link from instance %q to stack %q creates a cycle", src.Name, provider.StackName)
				}
				return nil, fmt.Errorf("failed linking instance %q with instance %q: %v", src.Name, provider.Name, err)
			}
		}
	}

	return g, nil
}

// findParameterProvider returns the instance providing the named parameter: the one whose stack
// declares it as a non-consumed parameter or serves it through a parameter provider. A requirement
// is therefore satisfied by whichever stack actually provides the parameter, so e.g. pgadmin
// composes with any stack serving the database connection parameters.
func (s Service) findParameterProvider(instances []*model.DeploymentInstance, consumer *model.DeploymentInstance, parameterName string) (*model.DeploymentInstance, *stack.Stack, error) {
	var providerInstance *model.DeploymentInstance
	var providerStack *stack.Stack
	for _, candidate := range instances {
		if candidate.StackName == consumer.StackName {
			continue
		}
		candidateStack, err := s.stackService.Find(candidate.StackName)
		if err != nil {
			return nil, nil, err
		}
		candidateParameter, hasParameter := candidateStack.Parameters[parameterName]
		_, hasProvider := candidateStack.ParameterProviders[parameterName]
		if (hasParameter && !candidateParameter.Consumed) || hasProvider {
			if providerInstance != nil {
				return nil, nil, errdef.NewBadRequest("parameter %q consumed by %q is provided by both %q and %q", parameterName, consumer.StackName, providerInstance.StackName, candidate.StackName)
			}
			providerInstance, providerStack = candidate, candidateStack
		}
	}
	if providerInstance == nil {
		return nil, nil, errdef.NewBadRequest("no instance provides parameter %q consumed by %q", parameterName, consumer.StackName)
	}
	return providerInstance, providerStack, nil
}

func (s Service) resolveParameters(deployment *model.Deployment) error {
	for _, instance := range deployment.Instances {
		stack, err := s.stackService.Find(instance.StackName)
		if err != nil {
			return err
		}

		instanceParameters := instance.Parameters
		err = rejectNonExistingParameters(instanceParameters, stack)
		if err != nil {
			return err
		}

		addDefaultParameterValues(instanceParameters, stack)

		err = validateParameters(instanceParameters, stack)
		if err != nil {
			return err
		}

		err = s.resolveConsumedParameters(deployment, instance, stack)
		if err != nil {
			return err
		}
	}

	return nil
}

// yamlLineBreaks are the characters YAML parsers treat as line breaks. Parameter values are
// rendered into helmfile YAML as is, so a value containing one could add keys of its own.
const yamlLineBreaks = "\r\n\u0085\u2028\u2029"

func validateParameters(instanceParameters model.DeploymentInstanceParameters, stack *stack.Stack) error {
	var errs []error
	for name, parameter := range instanceParameters {
		stackParameter := stack.Parameters[name]
		if !stackParameter.Multiline && strings.ContainsAny(parameter.Value, yamlLineBreaks) {
			errs = append(errs, fmt.Errorf("validation failed for parameter %s: must not contain line breaks", name))
			continue
		}
		if stackParameter.Validator != nil {
			err := stackParameter.Validator.Validate(parameter.Value)
			if err != nil {
				errs = append(errs, fmt.Errorf("validation failed for parameter %s: %v", name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// rejectMissingRequiredParameters refuses an instance that leaves a required parameter blank, which
// its helmfile would only refuse after the request had been accepted. A parameter in a group whose
// condition does not hold is not rendered, so it may be blank.
func rejectMissingRequiredParameters(instance *model.DeploymentInstance, stack *stack.Stack) error {
	conditions := make(map[string]*kube.Condition, len(stack.ParameterGroups))
	for _, group := range stack.ParameterGroups {
		conditions[group.Name] = group.When
	}

	var missing []string
	for name, stackParameter := range stack.Parameters {
		if !stackParameter.Required || !conditions[stackParameter.Group].Matches(instance.Parameters) {
			continue
		}
		if strings.TrimSpace(instance.Parameters[name].Value) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	slices.Sort(missing)
	return errdef.NewBadRequest("instance %q of stack %q is missing required parameters: %s", instance.Name, instance.StackName, strings.Join(missing, ", "))
}

func (s Service) resolveConsumedParameters(deployment *model.Deployment, instance *model.DeploymentInstance, stack *stack.Stack) error {
	for name, parameter := range instance.Parameters {
		stackParameter := stack.Parameters[name]
		if !stackParameter.Consumed {
			continue
		}

		sourceInstance, sourceStack, err := s.findParameterProvider(deployment.Instances, instance, name)
		if err != nil {
			return err
		}

		// consume from instance parameters
		if sourceInstanceParameter, ok := sourceInstance.Parameters[name]; ok {
			parameter.Value = sourceInstanceParameter.Value
		}

		// consume from provider
		if provider, ok := sourceStack.ParameterProviders[name]; ok {
			sourceInstance.Group = instance.Group
			value, err := provider.Provide(*sourceInstance)
			if err != nil {
				return fmt.Errorf("failed to provide value for instance %q parameter %q: %v", instance.Name, name, err)
			}
			parameter.Value = value
		}

		instance.Parameters[name] = parameter
	}
	return nil
}

func findInstanceByStackName(name string, deployment *model.Deployment) *model.DeploymentInstance {
	for _, instance := range deployment.Instances {
		if instance.StackName == name {
			return instance
		}
	}
	return nil
}

func rejectNonExistingParameters(instanceParameters model.DeploymentInstanceParameters, stack *stack.Stack) error {
	var errs []error
	for name := range instanceParameters {
		if _, ok := stack.Parameters[name]; !ok {
			errs = append(errs, fmt.Errorf("parameter not found on stack: %s", name))
		}
	}
	return errors.Join(errs...)
}

func addDefaultParameterValues(instanceParameters model.DeploymentInstanceParameters, stack *stack.Stack) {
	for name, stackParameter := range stack.Parameters {
		if _, ok := instanceParameters[name]; !ok {
			instanceParameter := model.DeploymentInstanceParameter{
				ParameterName: name,
			}

			if stackParameter.DefaultValue != nil {
				instanceParameter.Value = *stackParameter.DefaultValue
			}

			instanceParameters[name] = instanceParameter
		}
	}
}

// DeploymentOrder validates the deployment's instance graph and returns its instances in
// topological deploy order.
func (s Service) DeploymentOrder(deployment *model.Deployment) ([]*model.DeploymentInstance, error) {
	deploymentGraph, err := s.validateNoCycles(deployment.Instances)
	if err != nil {
		return nil, err
	}

	return deploymentOrder(deployment, deploymentGraph)
}

func (s Service) DeployInstance(ctx context.Context, token string, instance *model.DeploymentInstance, ttl uint, extraEnv map[string]string, filestoreBackup *model.Database) error {
	group, err := s.groupService.Find(ctx, instance.GroupName)
	if err != nil {
		return err
	}

	if err := kube.Reachable(group.Cluster); err != nil {
		return fmt.Errorf("group %q can't be deployed to: %w", group.Name, err)
	}

	if storageType(instance) == "s3" && filestoreBackup != nil {
		// A filestore restore can push the deploy past the client/load-balancer
		// timeout. Detach from the request context so the restore and the
		// subsequent ingress-class/cert-issuer discovery still run instead of
		// failing on a cancelled context, which would drop TLS from the ingress.
		// Only the s3 path needs this; other storage types deploy well within the
		// timeout and keep the request context so client cancellation still works.
		ctx = context.WithoutCancel(ctx)
		if err := s.restoreFilestoreToS3(ctx, instance, filestoreBackup); err != nil {
			return err
		}
	}

	if err := s.instanceRepository.SaveDeployState(ctx, instance, model.DeployStatusDeploying, ""); err != nil {
		return err
	}

	syncCtx, cancel := context.WithTimeout(ctx, DeployTimeout)
	defer cancel()

	syncCmd, err := s.helmfileService.sync(syncCtx, token, instance, group, ttl, extraEnv)
	if err != nil {
		return s.deployFailed(ctx, instance, "", err)
	}

	deployLog, deployErrorLog, err := commandExecutor(syncCmd, group.Cluster)
	// In recent versions of helmfile most of the command output is sent to stderr https://github.com/roboll/helmfile/pull/583
	s.logger.InfoContext(ctx, "Deploy log", "log", string(deployLog), "errorLog", string(deployErrorLog))
	if err != nil {
		failureLog := string(deployLog) + string(deployErrorLog)
		if errors.Is(syncCtx.Err(), context.DeadlineExceeded) {
			return s.deployFailed(ctx, instance, failureLog, fmt.Errorf("deploy exceeded the %s deadline", DeployTimeout))
		}
		if strings.Contains(string(deployErrorLog), fmt.Sprintf("namespaces %q not found", group.Namespace)) {
			return s.deployFailed(ctx, instance, failureLog, errdef.NewBadRequest("namespace %q does not exist", group.Namespace))
		}
		return s.deployFailed(ctx, instance, failureLog, fmt.Errorf("%w: %s", err, deployErrorLog))
	}

	// TODO: Encrypt before saving? Yes...
	err = s.instanceRepository.SaveDeployLog(ctx, instance, string(deployLog))
	instance.DeployLog = string(deployLog)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed saving deploy log", "error", err)
		return err
	}

	return s.instanceRepository.SaveDeployState(ctx, instance, model.DeployStatusDeployed, "")
}

// DeployLockStaleAfter is when a held deploy lock stops being believed. A restart clears locks
// outright, so this only covers a process that is alive while its deploy is not, and it is set well
// beyond any deploy a real deployment can produce.
const DeployLockStaleAfter = 2 * time.Hour

// AcquireDeployLock reports whether the caller now holds the deployment's deploy lock.
func (s Service) AcquireDeployLock(ctx context.Context, deploymentId uint) (bool, error) {
	return s.instanceRepository.AcquireDeployLock(ctx, deploymentId, DeployLockStaleAfter)
}

func (s Service) ReleaseDeployLock(ctx context.Context, deploymentId uint) error {
	return s.instanceRepository.ReleaseDeployLock(ctx, deploymentId)
}

// SetDeployStatus records where the instance's deploy stands, and for a failed one why it failed.
func (s Service) SetDeployStatus(ctx context.Context, instance *model.DeploymentInstance, status model.DeployStatus, reason string) error {
	return s.instanceRepository.SaveDeployState(ctx, instance, status, reason)
}

// AbandonDeploysInProgress settles the deploys that were running when the process last stopped.
// Their goroutines did not survive, so reporting them as still deploying would be a lie that never
// resolves.
func (s Service) AbandonDeploysInProgress(ctx context.Context) error {
	abandoned, err := s.instanceRepository.AbandonDeploysInProgress(ctx, "the deploy was interrupted by an instance manager restart")
	if err != nil {
		return err
	}
	if abandoned > 0 {
		s.logger.InfoContext(ctx, "Marked interrupted deploys as failed", "instances", abandoned)
	}
	return nil
}

// DeployTimeout bounds a single helmfile run, sync or destroy. It matches the purge precedent and is
// comfortably inside the lifetime of the access token the deploy refreshes for itself between
// instances.
const DeployTimeout = 30 * time.Minute

// deployFailed records what went wrong on the instance and returns the error unchanged, so a failed
// deploy leaves an account of itself rather than only a log line.
func (s Service) deployFailed(ctx context.Context, instance *model.DeploymentInstance, deployLog string, deployErr error) error {
	if deployLog != "" {
		if saveErr := s.instanceRepository.SaveDeployLog(ctx, instance, deployLog); saveErr != nil {
			s.logger.ErrorContext(ctx, "Failed saving deploy log", "error", saveErr)
		}
		instance.DeployLog = deployLog
	}
	if saveErr := s.instanceRepository.SaveDeployState(ctx, instance, model.DeployStatusFailed, deployErr.Error()); saveErr != nil {
		s.logger.ErrorContext(ctx, "Failed saving deploy status", "error", saveErr)
	}
	return deployErr
}

func (s Service) Delete(ctx context.Context, deploymentInstanceId uint) error {
	deploymentInstance, err := s.FindDeploymentInstanceById(ctx, deploymentInstanceId)
	if err != nil {
		return err
	}

	err = s.DeleteInstance(ctx, deploymentInstance.DeploymentID, deploymentInstance.ID)
	if err != nil {
		return err
	}

	deployment, err := s.FindDeploymentById(ctx, deploymentInstance.DeploymentID)
	if err != nil {
		return err
	}

	if len(deployment.Instances) == 0 {
		return s.DeleteDeployment(ctx, deployment)
	}

	return nil
}

// DeleteDeployment destroys every instance of the deployment and removes it. It takes the deploy
// lock for the duration, because a deploy and a destroy of the same release run helm against each
// other: a destroy that landed mid-deploy used to leave both operations timing out. A delete that
// finishes has nothing left to unlock, the deployment being gone, but one that fails anywhere has to
// give the lock back, or the deployment can never be deployed or deleted again.
//
// Dependents go before the instances they consume parameters from, and the first instance that
// cannot be destroyed stops the delete, so a retry still finds every provider a dependent needs. A
// deployment that has lost a provider anyway cannot be ordered by its dependencies, and is taken
// apart in the reverse of the order its instances were created in.
func (s Service) DeleteDeployment(ctx context.Context, deployment *model.Deployment) error {
	acquired, err := s.AcquireDeployLock(ctx, deployment.ID)
	if err != nil {
		return err
	}
	if !acquired {
		return errdef.NewConflict("deployment %d is being deployed and cannot be deleted until that finishes", deployment.ID)
	}

	deleted := false
	defer func() {
		if !deleted {
			s.releaseDeployLockOnFailedDelete(ctx, deployment.ID)
		}
	}()

	instances, err := s.DeploymentOrder(deployment)
	if err != nil {
		instances = slices.Clone(deployment.Instances)
		slices.SortFunc(instances, func(a, b *model.DeploymentInstance) int { return cmp.Compare(a.ID, b.ID) })
	}
	slices.Reverse(instances)

	for _, instance := range instances {
		if !deployment.Preset {
			if err := s.DestroyInstance(ctx, instance); err != nil {
				return fmt.Errorf("failed to destroy instance(%s) %q: %v", instance.StackName, instance.Name, err)
			}
		}

		if err := s.instanceRepository.DeleteDeploymentInstance(ctx, instance); err != nil {
			return fmt.Errorf("failed to delete instance(%s) %q: %v", instance.StackName, instance.Name, err)
		}
	}

	if err := s.instanceRepository.DeleteDeployment(ctx, deployment); err != nil {
		return err
	}

	deleted = true
	return nil
}

func (s Service) releaseDeployLockOnFailedDelete(ctx context.Context, deploymentId uint) {
	if err := s.ReleaseDeployLock(ctx, deploymentId); err != nil {
		s.logger.ErrorContext(ctx, "failed to release the deploy lock of a deployment that could not be deleted", "deploymentId", deploymentId, "error", err)
	}
}

func (s Service) DestroyInstance(ctx context.Context, instance *model.DeploymentInstance) error {
	if _, err := s.FindDeploymentInstanceById(ctx, instance.ID); err != nil {
		return err
	}

	group, err := s.groupService.Find(ctx, instance.GroupName)
	if err != nil {
		return err
	}

	destroyCtx, cancel := context.WithTimeout(ctx, DeployTimeout)
	defer cancel()

	destroyCmd, err := s.helmfileService.uninstall(destroyCtx, instance, group)
	if err != nil {
		return err
	}

	destroyLog, destroyErrorLog, err := commandExecutor(destroyCmd, group.Cluster)
	// In recent versions of helmfile most of the command output is sent to stderr https://github.com/roboll/helmfile/pull/583
	s.logger.InfoContext(ctx, "Destroy log", "log", string(destroyLog), "errorLog", string(destroyErrorLog))
	if err != nil {
		return fmt.Errorf("%w: %s", err, destroyErrorLog)
	}

	client, err := s.kubeClients.For(group.Cluster)
	if err != nil {
		return err
	}

	components, err := s.stackService.Components(instance.StackName)
	if err != nil {
		return err
	}

	// Deliberately not filtered by presence: PVC deletion skips selectors matching nothing, and a
	// storage type changed between deploys must not leave the previous component's volumes behind.
	var selectors []string
	for _, component := range components {
		selectors = append(selectors, component.PVCSelectors(instance)...)
	}

	result, err := client.DeletePVCs(ctx, instance.Group.Namespace, selectors)
	if len(result.Deleted) > 0 {
		s.logger.InfoContext(ctx, "Deleted persistent volume claims", "instance", instance.Name, "stack", instance.StackName, "namespace", group.Namespace, "claims", result.Deleted)
	}
	if len(result.UnmatchedSelectors) > 0 {
		s.logger.WarnContext(ctx, "Destroy matched no persistent volume claim, volumes may have been left behind", "instance", instance.Name, "stack", instance.StackName, "namespace", group.Namespace, "selectors", result.UnmatchedSelectors)
	}

	if len(result.Deleted) > 0 {
		err = errors.Join(err, client.WaitForPVCDeletion(ctx, instance.Group.Namespace, result.Deleted, PVCDeletionTimeout))
	}

	return err
}

// PVCDeletionTimeout bounds how long a destroy waits for its claims to go, which takes as long as the
// pods mounting them take to stop. A reset deploys right after the destroy, and must not find them
// still terminating.
const PVCDeletionTimeout = 5 * time.Minute

func deploymentOrder(deployment *model.Deployment, g graph.Graph[string, *model.DeploymentInstance]) ([]*model.DeploymentInstance, error) {
	instances, err := graph.TopologicalSort(g)
	if err != nil {
		return nil, fmt.Errorf("failed to order the deployment: %v", err)
	}

	slices.Reverse(instances)

	orderedInstances := make([]*model.DeploymentInstance, len(instances))
	for i, name := range instances {
		orderedInstances[i] = findInstanceByStackName(name, deployment)
	}

	return orderedInstances, nil
}

func (s Service) Pause(ctx context.Context, instance *model.DeploymentInstance) error {
	group, err := s.groupService.Find(ctx, instance.GroupName)
	if err != nil {
		return err
	}

	ks, err := s.kubeClients.For(group.Cluster)
	if err != nil {
		return err
	}

	return ks.Pause(ctx, instance)
}

func (s Service) Resume(ctx context.Context, instance *model.DeploymentInstance) error {
	group, err := s.groupService.Find(ctx, instance.GroupName)
	if err != nil {
		return err
	}

	ks, err := s.kubeClients.For(group.Cluster)
	if err != nil {
		return err
	}

	return ks.Resume(ctx, instance)
}

func (s Service) Restart(ctx context.Context, instance *model.DeploymentInstance, componentName, podName string) error {
	if podName != "" && componentName == "" {
		return errdef.NewBadRequest("restarting a replica requires a component selector")
	}

	group, err := s.groupService.Find(ctx, instance.GroupName)
	if err != nil {
		return err
	}

	client, err := s.kubeClients.For(group.Cluster)
	if err != nil {
		return err
	}

	components, instance, err := s.presentComponents(instance)
	if err != nil {
		return err
	}

	if len(components) == 0 {
		return errdef.NewBadRequest("stack %q has no components to restart", instance.StackName)
	}

	if componentName == "" {
		var errs error
		for _, component := range components {
			if err := component.Restart(ctx, client, instance); err != nil {
				errs = errors.Join(errs, fmt.Errorf("restarting component %q: %w", component.ComponentName(), err))
			}
		}
		return errs
	}

	component, err := kube.FindComponent(components, componentName)
	if err != nil {
		return err
	}
	if podName != "" {
		return component.RestartReplica(ctx, client, instance, podName)
	}
	return component.Restart(ctx, client, instance)
}

// resettableComponent returns the named component of an instance whose parameters are already
// decrypted, provided it supports resetting its data on its own.
func (s Service) resettableComponent(instance *model.DeploymentInstance, componentName string) (kube.DataResetter, error) {
	stack, err := s.stackService.Find(instance.StackName)
	if err != nil {
		return nil, err
	}

	component, err := kube.FindComponent(kube.PresentComponents(stack.Components, instance.Parameters), componentName)
	if err != nil {
		return nil, err
	}

	resetter, ok := component.(kube.DataResetter)
	if !ok || !slices.Contains(component.SupportedOperations(instance.Parameters), kube.OperationReset) {
		return nil, errdef.NewBadRequest("component %q of stack %q cannot be reset on its own", componentName, instance.StackName)
	}
	return resetter, nil
}

// CheckComponentReset reports why the named component of an instance with decrypted parameters
// cannot be reset on its own, so a reset is refused before it starts rather than failing in the
// background.
func (s Service) CheckComponentReset(instance *model.DeploymentInstance, componentName string) error {
	_, err := s.resettableComponent(instance, componentName)
	return err
}

// ResetComponentData throws away the data of the named component only. The next deploy of the
// instance seeds it again, and the instance's other components keep theirs.
func (s Service) ResetComponentData(ctx context.Context, instance *model.DeploymentInstance, componentName string) error {
	resetter, err := s.resettableComponent(instance, componentName)
	if err != nil {
		return err
	}

	group, err := s.groupService.Find(ctx, instance.GroupName)
	if err != nil {
		return err
	}

	client, err := s.kubeClients.For(group.Cluster)
	if err != nil {
		return err
	}

	return resetter.ResetData(ctx, client, instance)
}

type ComponentStatus struct {
	Name                string           `json:"name"`
	SupportedOperations []kube.Operation `json:"supportedOperations"`
	Replicas            []kube.Replica   `json:"replicas"`
}

// Components lists the instance's components with their supported operations and live replicas.
// Parameters are decrypted here since capability predicates evaluate real parameter values, so
// callers pass the instance as stored.
func (s Service) Components(ctx context.Context, instance *model.DeploymentInstance) ([]ComponentStatus, error) {
	group, err := s.groupService.Find(ctx, instance.GroupName)
	if err != nil {
		return nil, err
	}
	return s.componentsIn(ctx, instance, group)
}

func (s Service) componentsIn(ctx context.Context, instance *model.DeploymentInstance, group *model.Group) ([]ComponentStatus, error) {
	client, err := s.kubeClients.For(group.Cluster)
	if err != nil {
		return nil, err
	}

	stack, err := s.stackService.Find(instance.StackName)
	if err != nil {
		return nil, err
	}

	instance, err = s.instanceRepository.DecryptDeploymentInstance(instance, stack)
	if err != nil {
		return nil, err
	}

	components := kube.PresentComponents(stack.Components, instance.Parameters)
	statuses := make([]ComponentStatus, len(components))
	for i, component := range components {
		replicas, err := component.Replicas(ctx, client, instance)
		if err != nil {
			return nil, fmt.Errorf("listing replicas of component %q: %w", component.ComponentName(), err)
		}
		statuses[i] = ComponentStatus{
			Name:                component.ComponentName(),
			SupportedOperations: component.SupportedOperations(instance.Parameters),
			Replicas:            replicas,
		}
	}
	return statuses, nil
}

type InstanceComponents struct {
	InstanceID   uint              `json:"instanceId"`
	InstanceName string            `json:"instanceName"`
	StackName    string            `json:"stackName"`
	Components   []ComponentStatus `json:"components"`
	// ClusterUnreachableReason says why the components could not be listed. It is empty when the
	// cluster of the instance's group can be reached.
	ClusterUnreachableReason string `json:"clusterUnreachableReason,omitempty"`
}

// DeploymentComponents lists every instance's components with live replicas for a whole
// deployment. Each instance costs cluster round trips, so instances are queried concurrently; the
// cluster watch cache planned in the roadmap later swaps the implementation under this shape.
func (s Service) DeploymentComponents(ctx context.Context, deployment *model.Deployment) ([]InstanceComponents, error) {
	result := make([]InstanceComponents, len(deployment.Instances))
	group, groupCtx := errgroup.WithContext(ctx)
	for i, instance := range deployment.Instances {
		group.Go(func() error {
			result[i] = InstanceComponents{
				InstanceID:   instance.ID,
				InstanceName: instance.Name,
				StackName:    instance.StackName,
				Components:   []ComponentStatus{},
			}

			instanceGroup, err := s.groupService.Find(groupCtx, instance.GroupName)
			if err != nil {
				return err
			}
			if err := kube.Reachable(instanceGroup.Cluster); err != nil {
				result[i].ClusterUnreachableReason = err.Error()
				return nil
			}

			components, err := s.componentsIn(groupCtx, instance, instanceGroup)
			if err != nil {
				return fmt.Errorf("listing components of instance %q: %w", instance.Name, err)
			}
			result[i].Components = components
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return result, nil
}

// DefaultLogTailLines is how much of a log the API serves when the caller asks for no particular
// amount. Following a busy pod from the first line it ever wrote buries what is happening now.
const DefaultLogTailLines int64 = 1000

func (s Service) Logs(ctx context.Context, instance *model.DeploymentInstance, group *model.Group, componentName, podName, container string, tailLines *int64) (io.ReadCloser, error) {
	if podName != "" && componentName == "" {
		return nil, errdef.NewBadRequest("streaming the logs of a replica requires a component selector")
	}

	client, err := s.kubeClients.For(group.Cluster)
	if err != nil {
		return nil, err
	}

	if podName == "" {
		return client.Logs(ctx, instance, componentName, container, tailLines)
	}

	components, instance, err := s.presentComponents(instance)
	if err != nil {
		return nil, err
	}

	component, err := kube.FindComponent(components, componentName)
	if err != nil {
		return nil, err
	}

	replicas, err := component.Replicas(ctx, client, instance)
	if err != nil {
		return nil, err
	}

	if !slices.ContainsFunc(replicas, func(replica kube.Replica) bool { return replica.Name == podName }) {
		return nil, errdef.NewNotFound("pod %q not found for component %q", podName, componentName)
	}

	return client.PodLogs(ctx, instance.Group.Namespace, podName, container, tailLines)
}

// presentComponents returns the components of the instance's stack which are present given its
// parameters, along with the decrypted instance those parameters were read from.
func (s Service) presentComponents(instance *model.DeploymentInstance) ([]kube.Component, *model.DeploymentInstance, error) {
	stack, err := s.stackService.Find(instance.StackName)
	if err != nil {
		return nil, nil, err
	}

	instance, err = s.instanceRepository.DecryptDeploymentInstance(instance, stack)
	if err != nil {
		return nil, nil, err
	}

	return kube.PresentComponents(stack.Components, instance.Parameters), instance, nil
}

type GroupWithDeployments struct {
	Name        string              `json:"name"`
	Hostname    string              `json:"hostname"`
	Deployments []*model.Deployment `json:"deployments"`
}

func (s Service) FindDeployments(ctx context.Context, user *model.User) ([]GroupWithDeployments, error) {
	deployments, err := s.instanceRepository.FindDeployments(ctx, userGroupNames(user), false)
	if err != nil {
		return nil, err
	}

	if len(deployments) < 1 {
		return []GroupWithDeployments{}, nil
	}

	return s.groupDeployments(deployments)
}

// FindPresets returns the presets in the groups the user belongs to, newest first.
func (s Service) FindPresets(ctx context.Context, user *model.User) ([]*model.Deployment, error) {
	return s.instanceRepository.FindDeployments(ctx, userGroupNames(user), true)
}

func userGroupNames(user *model.User) []string {
	groups := append(user.Groups, user.AdminGroups...) //nolint:gocritic

	groupsByName := make(map[string]model.Group)
	for _, group := range groups {
		groupsByName[group.Name] = group
	}
	return slices.Collect(maps.Keys(groupsByName))
}

func (s Service) groupDeployments(deployments []*model.Deployment) ([]GroupWithDeployments, error) {
	groupsByName := map[string]*model.Group{}
	for _, deployment := range deployments {
		for _, instance := range deployment.Instances {
			groupsByName[instance.GroupName] = deployment.Group
		}
	}

	groupsWithDeployments := make([]GroupWithDeployments, len(groupsByName))
	for i, name := range slices.Collect(maps.Keys(groupsByName)) {
		groupWithDeployments := groupsWithDeployments[i]
		groupWithDeployments.Name = name
		groupWithDeployments.Hostname = groupsByName[name].Hostname
		for _, deployment := range deployments {
			if name == deployment.GroupName {
				groupWithDeployments.Deployments = append(groupWithDeployments.Deployments, deployment)
			}
		}

		slices.SortFunc(groupWithDeployments.Deployments, func(a, b *model.Deployment) int {
			return cmp.Compare(a.Name, b.Name)
		})

		groupsWithDeployments[i] = groupWithDeployments
	}

	slices.SortFunc(groupsWithDeployments, func(a, b GroupWithDeployments) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return groupsWithDeployments, nil
}

type PublicInstance struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Hostname    string    `json:"hostname"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type Category struct {
	Label     string           `json:"label"`
	Instances []PublicInstance `json:"instances"`
}

type GroupWithPublicInstances struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Categories  []Category `json:"categories"`
}

func (s Service) FindPublicInstances(ctx context.Context) ([]GroupWithPublicInstances, error) {
	instances, err := s.instanceRepository.FindPublicInstances(ctx)
	if err != nil {
		return nil, err
	}

	if len(instances) < 1 {
		return []GroupWithPublicInstances{}, nil
	}

	return s.groupPublicInstances(instances)
}

func (s Service) groupPublicInstances(instances []*model.DeploymentInstance) ([]GroupWithPublicInstances, error) {
	groupsByName := map[string]*model.Group{}
	for _, instance := range instances {
		groupsByName[instance.GroupName] = instance.Group
	}

	var groupsWithPublicInstances []GroupWithPublicInstances
	for name, group := range groupsByName {
		groupWithPublicInstances := GroupWithPublicInstances{
			Name:        name,
			Description: group.Description,
			Categories:  nil,
		}
		stableCategory := Category{Label: "Stable"}
		devCategory := Category{Label: "Under Development"}
		nightlyCategory := Category{Label: "Canary"}
		for _, instance := range instances {
			if instance.GroupName == name && instance.StackName == "dhis2-v2" {
				publicInstance := PublicInstance{
					Name:        instance.Name,
					Description: instance.Deployment.Description,
					Hostname:    fmt.Sprintf("https://%s/%s", instance.Group.Hostname, instance.Name),
					UpdatedAt:   instance.UpdatedAt,
				}
				if strings.HasPrefix(instance.Name, "dev") {
					devCategory.Instances = append(devCategory.Instances, publicInstance)
				}
				if strings.HasPrefix(instance.Name, "nightly") {
					nightlyCategory.Instances = append(nightlyCategory.Instances, publicInstance)
				}
				if strings.HasPrefix(instance.Name, "stable") {
					stableCategory.Instances = append(stableCategory.Instances, publicInstance)
				}
			}
		}

		if len(stableCategory.Instances) > 0 {
			groupWithPublicInstances.Categories = append(groupWithPublicInstances.Categories, stableCategory)
		}

		if len(devCategory.Instances) > 0 {
			groupWithPublicInstances.Categories = append(groupWithPublicInstances.Categories, devCategory)
		}

		if len(nightlyCategory.Instances) > 0 {
			groupWithPublicInstances.Categories = append(groupWithPublicInstances.Categories, nightlyCategory)
		}

		if len(groupWithPublicInstances.Categories) > 0 {
			groupsWithPublicInstances = append(groupsWithPublicInstances, groupWithPublicInstances)
		}
	}

	return groupsWithPublicInstances, nil
}

type InstanceStatus string

const (
	NotDeployed        InstanceStatus = "NotDeployed"
	Pending            InstanceStatus = "Pending"
	Booting            InstanceStatus = "Booting"
	BootingWithRestart InstanceStatus = "Booting (%d)"
	Running            InstanceStatus = "Running"
	Error              InstanceStatus = "Error"
)

func (s Service) GetStatus(ctx context.Context, instance *model.DeploymentInstance) (InstanceStatus, error) {
	ks, err := s.kubeClients.For(instance.Group.Cluster)
	if err != nil {
		return "", err
	}

	pod, err := ks.GetPod(ctx, instance.ID, "")
	if err != nil {
		if errdef.IsNotFound(err) {
			s.logger.Info("Pod not found, assuming not deployed", "instance", instance.ID, "group", instance.GroupName, "error", err)
			return NotDeployed, nil
		}
		return "", err
	}

	switch pod.Status.Phase {
	case v1.PodPending:
		initContainerErrorIndex := slices.IndexFunc(pod.Status.InitContainerStatuses, func(status v1.ContainerStatus) bool {
			return status.State.Waiting != nil && status.State.Waiting.Reason == "ImagePullBackOff"
		})
		if initContainerErrorIndex != -1 {
			status := pod.Status.InitContainerStatuses[initContainerErrorIndex]
			return InstanceStatus(string(Error) + ": " + status.State.Waiting.Message), nil
		}

		containerErrorIndex := slices.IndexFunc(pod.Status.ContainerStatuses, func(status v1.ContainerStatus) bool {
			return status.State.Waiting != nil && status.State.Waiting.Reason == "ImagePullBackOff"
		})
		if containerErrorIndex != -1 {
			status := pod.Status.ContainerStatuses[containerErrorIndex]
			return InstanceStatus(string(Error) + ": " + status.State.Waiting.Message), nil
		}
		return Pending, nil
	case v1.PodFailed:
		return Error, nil
	case v1.PodRunning:
		booting := slices.ContainsFunc(pod.Status.Conditions, func(condition v1.PodCondition) bool {
			return condition.Status == v1.ConditionFalse
		})
		if booting {
			initContainerStatuses := pod.Status.InitContainerStatuses
			if initContainerStatuses != nil {
				initContainerError := slices.ContainsFunc(initContainerStatuses, func(status v1.ContainerStatus) bool {
					return status.LastTerminationState.Terminated != nil && status.LastTerminationState.Terminated.Reason == "Error"
				})
				if initContainerError {
					status := fmt.Sprintf(string(BootingWithRestart), initContainerStatuses[0].RestartCount)
					return InstanceStatus(status), nil
				}
			}

			containerError := slices.ContainsFunc(pod.Status.ContainerStatuses, func(status v1.ContainerStatus) bool {
				return status.LastTerminationState.Terminated != nil && status.LastTerminationState.Terminated.Reason == "Error"
			})
			if containerError {
				status := fmt.Sprintf(string(BootingWithRestart), pod.Status.ContainerStatuses[0].RestartCount)
				return InstanceStatus(status), nil
			}

			return Booting, nil
		}
		return Running, nil
	}
	return "", fmt.Errorf("failed to get instance status")
}

func (s Service) FilestoreBackup(ctx context.Context, instance *model.DeploymentInstance, name string, database *model.Database) error {
	// Detach from the request context so the backup isn't cancelled if the client disconnects.
	ctx = context.WithoutCancel(ctx)

	group, err := s.groupService.Find(ctx, instance.GroupName)
	if err != nil {
		return err
	}

	// Re-fetch decrypted so STORAGE_TYPE and any external S3 credentials are populated.
	core, err := s.FindDecryptedDeploymentInstanceById(ctx, instance.ID)
	if err != nil {
		return err
	}

	streamer, err := s.filestoreStreamerFor(ctx, core, group.Cluster)
	if err != nil {
		return err
	}

	return s.backupFilestore(ctx, streamer, model.FilestoreName(name), database)
}

// backupFilestore uploads the tarball of the streamer over the file store of the database and
// links the two. The file store is resolved before the upload, so a refused backup overwrites nothing.
func (s Service) backupFilestore(ctx context.Context, streamer filestoreStreamer, name string, database *model.Database) error {
	filestore, err := s.filestoreToWrite(ctx, name, database)
	if err != nil {
		return err
	}

	location, err := url.Parse(filestore.Url)
	if err != nil {
		return err
	}
	key := strings.TrimPrefix(location.Path, "/")

	filestore.Size, err = NewBackupService(s.logger, s.s3Client).PerformBackup(ctx, streamer, s.s3Bucket, key)
	if err != nil {
		return err
	}

	err = s.instanceRepository.SaveFilestoreBackup(ctx, database.ID, filestore)
	if err != nil {
		return err
	}
	database.FilestoreID = filestore.ID

	return nil
}

// filestoreToWrite resolves the file store a backup of the database writes to: the one the database
// has, where it is, or else a new one of the given name in the group of the database. A name that
// is taken is refused, since the tarball behind it belongs to another database.
func (s Service) filestoreToWrite(ctx context.Context, name string, database *model.Database) (*model.Database, error) {
	if database.FilestoreID != 0 {
		linked, err := s.instanceRepository.FindDatabaseById(ctx, database.FilestoreID)
		if !errdef.IsNotFound(err) {
			return linked, err
		}
	}

	taken, err := s.instanceRepository.DatabaseNameTaken(ctx, database.GroupName, name)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, errdef.NewDuplicated("file store %q is already in use by another database", name)
	}

	return &model.Database{
		Name:      name,
		GroupName: database.GroupName,
		Url:       fmt.Sprintf("s3://%s/%s/%s", s.s3Bucket, database.GroupName, name),
		Type:      "fs",
		UserID:    database.UserID,
	}, nil
}

func (s Service) FindAllDeployments(ctx context.Context) ([]model.Deployment, error) {
	return s.instanceRepository.FindAllDeployments(ctx)
}

func (s Service) UpdateInstanceParameters(ctx context.Context, deploymentId, instanceId uint, parameters Parameters, public *bool) (*model.DeploymentInstance, error) {
	instance, err := s.FindDecryptedDeploymentInstanceById(ctx, instanceId)
	if err != nil {
		return nil, err
	}

	if instance.DeploymentID != deploymentId {
		return nil, errdef.NewBadRequest("instance %d does not belong to deployment %d", instanceId, deploymentId)
	}

	if public != nil {
		instance.Public = *public
	}

	stack, err := s.stackService.Find(instance.StackName)
	if err != nil {
		return nil, err
	}

	parameters, ignored := withoutConsumedParameters(parameters, stack)
	s.logIgnoredConsumedParameters(ctx, stack.Name, ignored)

	if err := s.rejectImmutableParameters(instance, parameters); err != nil {
		return nil, err
	}

	for name, parameter := range parameters {
		instance.Parameters[name] = model.DeploymentInstanceParameter{
			ParameterName: name,
			Value:         parameter.Value,
		}
	}

	deployment, err := s.FindDeploymentById(ctx, deploymentId)
	if err != nil {
		return nil, err
	}

	decryptedDeployment, err := s.decryptDeployment(deployment)
	if err != nil {
		return nil, err
	}

	for i, inst := range decryptedDeployment.Instances {
		if inst.ID == instanceId {
			decryptedDeployment.Instances[i] = instance
			break
		}
	}

	_, err = s.validateNoCycles(decryptedDeployment.Instances)
	if err != nil {
		return nil, errdef.NewBadRequest("failed to validate instance: %v", err)
	}

	err = s.resolveParameters(decryptedDeployment)
	if err != nil {
		return nil, errdef.NewBadRequest("failed to resolve parameters: %v", err)
	}

	if err := rejectMissingRequiredParameters(instance, stack); err != nil {
		return nil, err
	}

	err = s.instanceRepository.SaveInstance(ctx, instance, stack)
	if err != nil {
		return nil, err
	}

	return instance, nil
}
