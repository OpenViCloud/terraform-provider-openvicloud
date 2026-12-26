// Package functionsecret is the openvicloud_function_secret resource: a named secret of the tenant that functions
// refer to. The API keeps every value encrypted and never returns it, so Terraform keeps the configured value in state
// like any sensitive value (titan-ops features/terraform-provider/design.md#read-desired).
package functionsecret

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	// The API takes a secret value of 1 to 4096 bytes of UTF-8.
	minValueBytes = 1
	maxValueBytes = 4096
	maxNameLength = 128
)

type functionSecret struct{ client *api.ClientWithResponses }

type model struct {
	Id      types.String `tfsdk:"id"`
	Name    types.String `tfsdk:"name"`
	Value   types.String `tfsdk:"value"`
	Version types.Int32  `tfsdk:"version"`
}

func New() resource.Resource { return &functionSecret{} }

var (
	_ resource.ResourceWithConfigure   = &functionSecret{}
	_ resource.ResourceWithImportState = &functionSecret{}
)

func (r *functionSecret) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_function_secret"
}

// valueBytes counts the value in bytes, as the API does; stringvalidator.LengthBetween counts characters.
type valueBytes struct{}

func (valueBytes) Description(ctx context.Context) string {
	return "between 1 and 4096 bytes of UTF-8"
}

func (v valueBytes) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (valueBytes) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if problem := CheckValue(req.ConfigValue.ValueString()); problem != "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid secret value", problem)
	}
}

// CheckValue is the API's rule for a secret value: 1 to 4096 bytes of UTF-8. It returns the problem, or "".
func CheckValue(value string) string {
	switch size := len(value); {
	case size < minValueBytes:
		return "a secret value must have at least 1 byte"
	case size > maxValueBytes:
		return "a secret value is at most " + strconv.Itoa(maxValueBytes) + " bytes of UTF-8; this one is " + strconv.Itoa(size) + " bytes (" + strconv.Itoa(utf8.RuneCountInString(value)) + " characters)"
	}
	return ""
}

// versionFollowsValue makes `version` known-after-apply only when the value changes, which adds a version. After an
// import the state has no value and the next apply only records it, so the version stays.
type versionFollowsValue struct{}

func (versionFollowsValue) Description(ctx context.Context) string {
	return "a changed value adds a version"
}

func (v versionFollowsValue) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (versionFollowsValue) PlanModifyInt32(ctx context.Context, req planmodifier.Int32Request, resp *planmodifier.Int32Response) {
	if req.State.Raw.IsNull() {
		return
	}
	var planned, stored types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("value"), &planned)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("value"), &stored)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if stored.IsNull() || planned.Equal(stored) {
		resp.PlanValue = req.StateValue
	}
}

func (r *functionSecret) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A secret of the tenant for functions (openvicloud_function). A changed value adds a version to the " +
			"secret in place; a running function keeps the version it was deployed with until a new function version is " +
			"deployed. The API never returns the value: Terraform keeps the configured one in state like other sensitive " +
			"values, so protect the state.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Description: "The name of the secret."},
			"name": schema.StringAttribute{
				Required: true, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Description: "Up to 128 letters, digits and underscores, starting with a letter or underscore; unique in the tenant. A change replaces the secret.",
				Validators: []validator.String{
					stringvalidator.LengthAtMost(maxNameLength),
					stringvalidator.RegexMatches(regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`), "letters, digits and underscores, starting with a letter or underscore"),
				},
			},
			"value": schema.StringAttribute{
				Required: true, Sensitive: true,
				Description: "The secret, 1 to 4096 bytes of UTF-8. Set it from a sensitive variable. A change adds a version. " +
					"After an import the state has none yet and the next apply only records the configured value.",
				Validators: []validator.String{valueBytes{}},
			},
			"version": schema.Int32Attribute{
				Computed: true, PlanModifiers: []planmodifier.Int32{versionFollowsValue{}},
				Description: "The latest version of the secret (1 for a new secret; every changed value adds one). " +
					"A function that names this secret with version \"latest\" is pinned to the number current at its upload.",
			},
		},
	}
}

func (r *functionSecret) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*api.ClientWithResponses)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", "the provider handed over something that is not an API client")
		return
	}
	r.client = client
}

// sendVersion sends a create-like request that answers 201 {version}; every send carries one Idempotency-Key.
func sendVersion(sleep func(time.Duration), send func(key string) (*int32, *http.Response, []byte, error)) (int32, error) {
	text, err := api.SendCreate(sleep, func(key string) (*string, *http.Response, []byte, error) {
		version, response, body, err := send(key)
		if err != nil || version == nil {
			return nil, response, body, err
		}
		value := strconv.Itoa(int(*version))
		return &value, response, body, nil
	})
	if err != nil {
		return 0, err
	}
	number, err := strconv.ParseInt(text, 10, 32)
	return int32(number), err
}

func (r *functionSecret) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name, value := plan.Name.ValueString(), plan.Value.ValueString()
	version, err := sendVersion(time.Sleep, func(key string) (*int32, *http.Response, []byte, error) {
		params := &api.TitanInfrastructureEndpointsFunctionSecretCreateFunctionSecretEndpointParams{IdempotencyKey: key}
		response, err := r.client.TitanInfrastructureEndpointsFunctionSecretCreateFunctionSecretEndpointWithResponse(ctx, params,
			api.CreateFunctionSecretCommand{Name: &name, Value: &value})
		if err != nil {
			return nil, nil, nil, err
		}
		var version *int32
		if response.JSON201 != nil {
			version = response.JSON201.Version
		}
		return version, response.HTTPResponse, response.Body, nil
	})
	if err != nil {
		resp.Diagnostics.AddError("Creating the function secret failed", err.Error())
		return
	}
	plan.Id = plan.Name
	plan.Version = types.Int32Value(version)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// find reads the list of the tenant's secrets (the API has no GET of one secret); the list never carries a value.
func (r *functionSecret) find(ctx context.Context, name string) (*api.FunctionSecretQueryResult, error) {
	response, err := r.client.TitanInfrastructureEndpointsFunctionSecretListFunctionSecretsEndpointWithResponse(ctx)
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New(api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
	}
	for _, secret := range *response.JSON200 {
		if secret.Name != nil && *secret.Name == name {
			found := secret
			return &found, nil
		}
	}
	return nil, nil
}

func (r *functionSecret) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	found, err := r.find(ctx, state.Id.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Reading the function secret failed", err.Error())
		return
	}
	if found == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	// The value stays as configured (the API never returns it); the version is the API's latest one.
	state.Name = types.StringValue(state.Id.ValueString())
	if found.LatestVersion != nil {
		state.Version = types.Int32Value(*found.LatestVersion)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *functionSecret) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// An imported secret has no value in state: the configured one is only recorded, as the API cannot tell whether
	// it is the one it holds. A value that changes from one in state adds a version.
	if !state.Value.IsNull() && !plan.Value.Equal(state.Value) {
		value := plan.Value.ValueString()
		version, err := sendVersion(time.Sleep, func(key string) (*int32, *http.Response, []byte, error) {
			params := &api.TitanInfrastructureEndpointsFunctionSecretAddFunctionSecretVersionEndpointParams{IdempotencyKey: key}
			response, err := r.client.TitanInfrastructureEndpointsFunctionSecretAddFunctionSecretVersionEndpointWithResponse(ctx,
				state.Id.ValueString(), params, api.AddFunctionSecretVersionBody{Value: &value})
			if err != nil {
				return nil, nil, nil, err
			}
			var version *int32
			if response.JSON201 != nil {
				version = response.JSON201.Version
			}
			return version, response.HTTPResponse, response.Body, nil
		})
		if err != nil {
			resp.Diagnostics.AddError("Adding a version to the function secret failed", err.Error())
			return
		}
		state.Version = types.Int32Value(version)
	}
	state.Value = plan.Value
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *functionSecret) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	response, err := r.client.TitanInfrastructureEndpointsFunctionSecretDeleteFunctionSecretEndpointWithResponse(ctx, state.Id.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Deleting the function secret failed", err.Error())
		return
	}
	switch response.StatusCode() {
	case http.StatusNoContent, http.StatusNotFound:
		return
	case http.StatusConflict:
		// FUNCTION_SECRET_IN_USE: the title names the functions whose running or deploying version still uses it.
		resp.Diagnostics.AddError("The function secret is still in use",
			api.Explain(api.ProblemOf(response.HTTPResponse, response.Body))+
				"\nDeploy those functions without this secret (or destroy them) first, then delete the secret.")
	default:
		resp.Diagnostics.AddError("Deleting the function secret failed", api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
	}
}

// ImportState takes the name of the secret.
func (r *functionSecret) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
