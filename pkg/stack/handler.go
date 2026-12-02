package stack

import (
	"fmt"
	"net/http"
	"slices"

	"github.com/dhis2-sre/im-manager/internal/errdef"
	"github.com/dhis2-sre/im-manager/pkg/kube"

	"github.com/gin-gonic/gin"
)

func NewHandler(service Service) Handler {
	return Handler{
		service,
	}
}

type Handler struct {
	service Service
}

// Find stack
func (h Handler) Find(c *gin.Context) {
	// swagger:route GET /stacks/{name} stack
	//
	// Find stack
	//
	// Find stack by name
	//
	// Security:
	//  oauth2:
	//
	// Responses:
	//   200: Stack
	//   401: Error
	//   403: Error
	//   404: Error
	//   415: Error
	name := c.Param("name")
	if name == "" {
		badRequest := errdef.NewBadRequest("stack name missing")
		_ = c.Error(badRequest)
		return
	}

	stack, err := h.service.Find(name)
	if err != nil {
		_ = c.Error(err)
		return
	}

	c.JSON(http.StatusOK, toResponseStack(*stack))
}

func toResponseStack(stack Stack) StackResponse {
	s := StackResponse{Name: stack.Name}

	s.Requires = make([]StackResponse, len(stack.Requires))
	for i, require := range stack.Requires {
		s.Requires[i] = StackResponse{Name: require.Name}
	}

	s.Companions = make([]StackCompanionResponse, len(stack.Companions))
	for i, companion := range stack.Companions {
		s.Companions[i] = StackCompanionResponse{Name: companion.Stack.Name, When: companion.When}
	}

	s.ParameterGroups = stack.ParameterGroups
	s.Endpoints = stack.Endpoints

	for parameterName, parameter := range stack.Parameters {
		parameterType, allowedValues := servedTypeAndAllowedValues(parameter.Validator)
		s.Parameters = append(s.Parameters, StackParameterResponse{
			ParameterName:   parameterName,
			DisplayName:     parameter.DisplayName,
			DefaultValue:    parameter.DefaultValue,
			Consumed:        parameter.Consumed,
			Priority:        parameter.Priority,
			Sensitive:       parameter.Sensitive,
			Required:        parameter.Required,
			ImmutableReason: parameter.ImmutableReason,
			Description:     parameter.Description,
			AddOn:           parameter.AddOn,
			Primary:         parameter.Primary,
			Section:         parameter.Section,
			Type:            parameterType,
			AllowedValues:   allowedValues,
			Group:           parameter.Group,
		})
	}

	return s
}

// parameterTypeBoolean is the type served for a parameter that switches something on or off.
const parameterTypeBoolean = "boolean"

// servedTypeAndAllowedValues derives the type and allowed values served for a parameter from its
// validator, so a form offers the values the backend accepts from the one declaration deciding them.
func servedTypeAndAllowedValues(validator Validator) (string, []string) {
	switch validator := validator.(type) {
	case booleanValidator:
		return parameterTypeBoolean, slices.Clone(booleanValues)
	case Choice:
		return "", slices.Clone(validator)
	default:
		return "", nil
	}
}

// swagger:model StackParameter
type StackParameterResponse struct {
	ParameterName string  `json:"parameterName"`
	DisplayName   string  `json:"displayName"`
	DefaultValue  *string `json:"defaultValue,omitempty"`
	Consumed      bool    `json:"consumed"`
	Priority      uint    `json:"priority"`
	Sensitive     bool    `json:"sensitive"`
	// Required says the parameter must have a value for the stack to deploy.
	Required bool `json:"required"`
	// ImmutableReason says why the parameter cannot be changed once the instance has been deployed;
	// empty means it can.
	ImmutableReason string `json:"immutableReason,omitempty"`
	// Description says what the parameter is for, in a sentence to show beside it.
	Description string `json:"description,omitempty"`
	// AddOn says this 'true'/'false' parameter switches on an optional part of the instance, to be
	// offered as something to add rather than as one more setting.
	AddOn bool `json:"addOn,omitempty"`
	// Primary says the parameter is shown up front rather than under the advanced settings of its
	// group, which is where a parameter without it goes.
	Primary bool `json:"primary,omitempty"`
	// Section names the one of its group's sections the parameter is listed under among the
	// advanced settings; empty means after them.
	Section string `json:"section,omitempty"`
	// Type says what the parameter's value stands for beyond a string: "boolean" is 'true' or
	// 'false', switching something on or off. Empty means any other value.
	Type string `json:"type,omitempty"`
	// AllowedValues are the only values the parameter accepts, the same ones deploying or updating
	// an instance validates it against; empty means it is not limited to a list.
	AllowedValues []string `json:"allowedValues,omitempty"`
	Group         string   `json:"group,omitempty"`
}

// swagger:model Stack
type StackResponse struct {
	Name            string                   `json:"name"`
	Parameters      []StackParameterResponse `json:"parameters,omitempty"`
	ParameterGroups []ParameterGroup         `json:"parameterGroups,omitempty"`
	Requires        []StackResponse          `json:"requires,omitempty"`
	Companions      []StackCompanionResponse `json:"companions,omitempty"`
	Endpoints       []Endpoint               `json:"endpoints,omitempty"`
}

// StackCompanionResponse names a stack that can be deployed alongside this one. Like Requires it
// carries only the name, so a client fetches that stack to learn its parameters. When it has a
// condition, the companion applies only while that condition holds over this stack's parameters.
// swagger:model StackCompanion
type StackCompanionResponse struct {
	Name string          `json:"name"`
	When *kube.Condition `json:"when,omitempty"`
}

// FindAll stack
func (h Handler) FindAll(c *gin.Context) {
	// swagger:route GET /stacks stacks
	//
	// Find all stacks
	//
	// Find all stacks...
	//
	// Security:
	//  oauth2:
	//
	// Responses:
	//   200: Stacks
	//   401: Error
	//   403: Error
	//   404: Error
	//   415: Error
	stacks, err := h.service.FindAll()
	if err != nil {
		_ = c.Error(fmt.Errorf("error loading stacks: %w", err))
		return
	}

	response := make([]StackResponse, len(stacks))
	for i, stack := range stacks {
		response[i] = toResponseStack(stack)
	}
	c.JSON(http.StatusOK, response)
}
