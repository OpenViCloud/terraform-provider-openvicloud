package function

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
	"github.com/OpenViCloud/terraform-provider-openvicloud/wait"
	"github.com/hashicorp/terraform-plugin-framework-validators/int32validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int32default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	timeout  = 10 * time.Minute
	interval = 5 * time.Second
)

var realClock = wait.Clock{Now: time.Now, Sleep: time.Sleep}

// pollEvery is how long a wait sleeps between two polls; tests of the provider shorten it with SetPollInterval.
var pollEvery = interval

// SetPollInterval changes the time between two polls of a wait and returns what restores it. Only tests call it.
func SetPollInterval(d time.Duration) (restore func()) {
	before := pollEvery
	pollEvery = d
	return func() { pollEvery = before }
}

type function struct{ client *api.ClientWithResponses }

type model struct {
	Id                 types.String `tfsdk:"id"`
	Name               types.String `tfsdk:"name"`
	ClusterId          types.String `tfsdk:"cluster_id"`
	Runtime            types.String `tfsdk:"runtime"`
	Handler            types.String `tfsdk:"handler"`
	MemoryMib          types.Int32  `tfsdk:"memory_mib"`
	TimeoutSeconds     types.Int32  `tfsdk:"timeout_seconds"`
	CronTimeoutSeconds types.Int32  `tfsdk:"cron_timeout_seconds"`
	MinInstances       types.Int32  `tfsdk:"min_instances"`
	MaxInstances       types.Int32  `tfsdk:"max_instances"`
	Schedule           types.String `tfsdk:"schedule"`
	Environment        types.Map    `tfsdk:"environment"`
	SecretEnvironment  types.Map    `tfsdk:"secret_environment"`
	Filename           types.String `tfsdk:"filename"`
	SourceCodeHash     types.String `tfsdk:"source_code_hash"`
	Url                types.String `tfsdk:"url"`
	VersionNumber      types.Int32  `tfsdk:"version_number"`
}

func New() resource.Resource { return &function{} }

var (
	_ resource.ResourceWithConfigure   = &function{}
	_ resource.ResourceWithImportState = &function{}
	_ resource.ResourceWithModifyPlan  = &function{}
)

func (r *function) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_function"
}

// envNames checks the keys of a map of environment variables or secret references.
type envNames struct{}

func (envNames) Description(ctx context.Context) string { return "valid environment variable names" }

func (v envNames) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (envNames) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if problem := EnvName(req.ConfigValue.ValueString()); problem != "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid variable name", problem)
	}
}

// secretVersion checks the version of a secret_environment entry.
type secretVersion struct{}

func (secretVersion) Description(ctx context.Context) string {
	return `"latest" or a positive whole number`
}

func (v secretVersion) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (secretVersion) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := SecretVersion(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid secret version", err.Error())
	}
}

func (r *function) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "A function of the tenant: the code in a zip, its runtime and its configuration. Every change of the code " +
			"(source_code_hash) or of runtime, handler, memory_mib, timeout_seconds, cron_timeout_seconds, min_instances, max_instances, schedule, " +
			"environment or secret_environment uploads a new immutable version and deploys it; the function keeps its id and URL. " +
			"Only name and cluster_id replace the function. Create and update wait until the version is running. " +
			"The access key of the function's URL is not managed here.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, PlanModifiers: keep},
			"name": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				Description: "Up to 100 letters, digits, hyphens and underscores, starting with a letter or digit. A change replaces the function.",
				Validators: []validator.String{
					stringvalidator.LengthAtMost(100),
					stringvalidator.RegexMatches(regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`), "letters, digits, hyphens and underscores, starting with a letter or digit"),
				},
			},
			"cluster_id": schema.StringAttribute{
				Optional: true, Computed: true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplace()},
				Description: "The function cluster. When not set and the tenant sees exactly one function cluster (GET /v1/function-clusters), " +
					"that one; with none or several, create fails and asks for it. A change replaces the function.",
			},
			"runtime": schema.StringAttribute{
				Required:    true,
				Description: "The runtime, as the portal lists it (for example `python3.15`). A change uploads a new version; it does not replace the function.",
			},
			"handler": schema.StringAttribute{
				Optional:    true,
				Description: "Python and Node.js: the file and function, `<path>.<function>` (for example `app.handler`): dotted identifiers of letters, digits and underscores, not starting with a digit, at least two, at most 128 characters. Go has no handler.",
				Validators:  []validator.String{handlerName{}},
			},
			"memory_mib": schema.Int32Attribute{
				Optional: true, Computed: true, Default: int32default.StaticInt32(256),
				Description: "Memory of an instance in MiB: one of 256, 512, 1024 or 2048; the CPU follows the memory (1 vCPU for each GiB). Defaults to 256.",
				Validators:  []validator.Int32{memorySizeValidator()},
			},
			"timeout_seconds": schema.Int32Attribute{
				Optional: true, Computed: true, Default: int32default.StaticInt32(30),
				Description: "How long one call to the function's URL may run, 15 to 60 seconds: the time a cold call needs to start the instance counts against it. " +
					"A call through the internet is cut at about 100 seconds, so the most is 60. Defaults to 30.",
				Validators: []validator.Int32{int32validator.Between(15, 60)},
			},
			"cron_timeout_seconds": schema.Int32Attribute{
				Optional: true,
				Description: "How long one run on the schedule may last, 15 to 300 seconds, and only with a schedule. The time a cron run needs to start the instance counts against it. " +
					"Left out, a run may last timeout_seconds.",
				Validators: []validator.Int32{int32validator.Between(15, 300)},
			},
			"min_instances": schema.Int32Attribute{
				Optional: true, Computed: true, Default: int32default.StaticInt32(0),
				Description: "Instances kept running even when nothing calls the function, 0 to 9, below max_instances. They are billed like any running instance. " +
					"The min_instances of all the tenant's functions together are at most 10. A change uploads a new version. Defaults to 0.",
				Validators: []validator.Int32{int32validator.Between(0, 9)},
			},
			"max_instances": schema.Int32Attribute{
				Optional: true, Computed: true, Default: int32default.StaticInt32(10),
				Description: "The most instances the function scales out to, 1 to 10, above min_instances. A change uploads a new version. Defaults to 10.",
				Validators:  []validator.Int32{int32validator.Between(1, 10)},
			},
			"schedule": schema.StringAttribute{
				Optional:    true,
				Description: "A cron schedule of five fields separated by one space, in UTC, at most once a minute; the function is also called on it. Each field is `*` or numbers, ranges and steps within its bounds (minute 0-59, hour 0-23, day of month 1-31, month 1-12, day of week 0-6); no names or macros.",
				Validators:  []validator.String{cronFields{}},
			},
			"environment": schema.MapAttribute{
				ElementType: types.StringType, Optional: true,
				Description: "Environment variables of the version, in plain text: the API returns them as they are. Put credentials in secret_environment. " +
					"The values are stored in the Terraform state and shown in plans: use `secret_environment` for anything secret. " +
					"Names are letters, digits and underscores; `TITAN_*`, `PORT` and the names Knative sets are reserved.",
				Validators: []validator.Map{mapvalidator.KeysAre(envNames{})},
			},
			"secret_environment": schema.MapNestedAttribute{
				Optional: true,
				Description: "Secrets (openvicloud_function_secret) delivered as environment variables, by variable name. " +
					"A version is pinned when the new function version is uploaded: a later version of the secret reaches the function " +
					"only when a new function version is deployed, so a rotation of the secret is not applied by itself. Set `version` to " +
					"`tostring(openvicloud_function_secret.<name>.version)` to have the rotation plan a new function version.",
				Validators: []validator.Map{mapvalidator.KeysAre(envNames{})},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"secret": schema.StringAttribute{Required: true, Description: "The name of the secret."},
					"version": schema.StringAttribute{
						Optional: true, Computed: true, Default: stringdefault.StaticString(latest),
						Description: `"latest" (the default, the newest version at upload) or a positive whole number.`,
						Validators:  []validator.String{secretVersion{}},
					},
				}},
			},
			"filename": schema.StringAttribute{
				Required: true,
				Description: "Path of the zip with the function's code, at most 50 MiB. Read when a version is uploaded; the file must exist then, " +
					"not at plan.",
			},
			"source_code_hash": schema.StringAttribute{
				Optional: true,
				Description: "Set it to `filebase64sha256(filename)` (or `data.archive_file.<name>.output_base64sha256`): a changed hash uploads the " +
					"zip as a new version. Without it a changed zip is not noticed; only a changed filename is. " +
					"After an import the state has none and the next apply only records it.",
			},
			"url": schema.StringAttribute{
				Computed: true, PlanModifiers: keep,
				Description: "The address of the function once it is deployed; null when the API has no function domain.",
			},
			"version_number": schema.Int32Attribute{
				Computed:    true,
				Description: "The number of the version that runs (1, 2, 3, …). Read sets it to the running version when the API names one, also a version deployed from outside Terraform.",
			},
		},
	}
}

func (r *function) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// ModifyPlan makes version_number known-after-apply only when the apply uploads a new version; with nothing to upload
// the plan keeps the state's number, and an apply twice with no change is empty.
func (r *function) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	number := state.VersionNumber
	if needsNewVersion(plan, state) {
		number = types.Int32Unknown()
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("version_number"), number)...)
}

func (r *function) get(ctx context.Context, id string) (*api.FunctionQueryResult, int, error) {
	response, err := r.client.TitanInfrastructureEndpointsFunctionGetFunctionEndpointWithResponse(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if response.JSON200 == nil {
		return nil, response.StatusCode(), errors.New(api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
	}
	return response.JSON200, response.StatusCode(), nil
}

func (r *function) versions(ctx context.Context, id string) ([]api.FunctionVersionQueryResult, error) {
	response, err := r.client.TitanInfrastructureEndpointsFunctionListFunctionVersionsEndpointWithResponse(ctx, id)
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New(api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
	}
	return *response.JSON200, nil
}

// resolveCluster is cluster_id, or the tenant's only function cluster when it is not set.
func (r *function) resolveCluster(ctx context.Context, configured types.String) (string, error) {
	if !configured.IsNull() && !configured.IsUnknown() && configured.ValueString() != "" {
		return configured.ValueString(), nil
	}
	response, err := r.client.TitanInfrastructureEndpointsCatalogListFunctionClustersEndpointWithResponse(ctx)
	if err != nil {
		return "", err
	}
	if response.JSON200 == nil {
		return "", errors.New(api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
	}
	var ids []string
	for _, cluster := range *response.JSON200 {
		if cluster.Id != nil {
			ids = append(ids, *cluster.Id)
		}
	}
	switch len(ids) {
	case 1:
		return ids[0], nil
	case 0:
		return "", errors.New("cluster_id is not set and this OpenViCloud offers no function cluster")
	}
	return "", fmt.Errorf("cluster_id is not set and there are %d function clusters (%s): set cluster_id", len(ids), strings.Join(ids, ", "))
}

// deploy uploads one version of the function as plan describes it, deploys it and waits until it runs. It returns the
// function as the API then shows it and the number of the new version.
func (r *function) deploy(ctx context.Context, id string, plan model) (*api.FunctionQueryResult, int32, error) {
	config, diags := uploadConfig(ctx, plan)
	if diags.HasError() {
		return nil, 0, errors.New(diags.Errors()[0].Detail())
	}
	// A deploy while another waits is refused: wait it out (an apply interrupted, a deploy from the portal).
	var last lastAnswer
	err := wait.Until(ctx, realClock, timeout, pollEvery, r.pollDeployable(id, &last))
	if err != nil {
		return nil, 0, fmt.Errorf("waiting for the function's pending deploy: %w", last.timeout(err))
	}
	versionId, err := upload(ctx, r.client, time.Sleep, id, config, plan.Filename.ValueString())
	if err != nil {
		return nil, 0, fmt.Errorf("uploading the code: %w", err)
	}
	_, err = api.SendRepeatable(time.Sleep, func() (*http.Response, []byte, error) {
		response, err := r.client.TitanInfrastructureEndpointsFunctionDeployFunctionEndpointWithResponse(ctx, id, api.DeployFunctionBody{VersionId: versionId})
		if err != nil {
			return nil, nil, err
		}
		return response.HTTPResponse, response.Body, nil
	}, http.StatusAccepted)
	if err != nil {
		return nil, 0, fmt.Errorf("deploying version %s: %w", versionId, err)
	}
	var found *api.FunctionQueryResult
	last = lastAnswer{}
	err = wait.Until(ctx, realClock, timeout, pollEvery, r.pollDeployed(id, versionId, &found, &last))
	if err != nil {
		return nil, 0, fmt.Errorf("waiting for the version to run: %w", last.timeout(err))
	}
	all, err := r.versions(ctx, id)
	if err != nil {
		return nil, 0, fmt.Errorf("reading the new version: %w", err)
	}
	for _, v := range all {
		if v.Id != nil && *v.Id == versionId && v.Number != nil {
			return found, *v.Number, nil
		}
	}
	return nil, 0, fmt.Errorf("version %s runs but is not in the function's version list", versionId)
}

func (r *function) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// The zip is checked before the first request: a missing or oversized file must not leave a function behind.
	if err := CheckCode(plan.Filename.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("filename"), "The code zip cannot be uploaded", err.Error())
		return
	}
	cluster, err := r.resolveCluster(ctx, plan.ClusterId)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("cluster_id"), "No function cluster to create the function in", err.Error())
		return
	}
	name := plan.Name.ValueString()
	id, err := api.SendCreate(time.Sleep, func(key string) (*string, *http.Response, []byte, error) {
		params := &api.TitanInfrastructureEndpointsFunctionCreateFunctionEndpointParams{IdempotencyKey: key}
		response, err := r.client.TitanInfrastructureEndpointsFunctionCreateFunctionEndpointWithResponse(ctx, params,
			api.CreateFunctionCommand{Name: name, ClusterId: cluster})
		if err != nil {
			return nil, nil, nil, err
		}
		var id *string
		if response.JSON201 != nil {
			id = response.JSON201.FunctionId
		}
		return id, response.HTTPResponse, response.Body, nil
	})
	if err != nil {
		resp.Diagnostics.AddError("Creating the function failed", err.Error())
		return
	}
	// The id goes into state before the upload and the wait: a create that fails later leaves a tainted resource that
	// destroy can clean up, not a function Terraform does not know about.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)

	found, number, err := r.deploy(ctx, id, plan)
	if err != nil {
		resp.Diagnostics.AddError("Deploying the function failed", err.Error())
		return
	}
	plan.Id = types.StringValue(id)
	plan.ClusterId = types.StringValue(cluster)
	plan.Url = textOf(found.Url)
	plan.VersionNumber = types.Int32Value(number)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *function) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.Id.ValueString()
	response, err := r.client.TitanInfrastructureEndpointsFunctionGetFunctionEndpointWithResponse(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError("Reading the function failed", err.Error())
		return
	}
	if response.StatusCode() == http.StatusNotFound {
		resp.State.RemoveResource(ctx)
		return
	}
	if response.JSON200 == nil {
		resp.Diagnostics.AddError("Reading the function failed", api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
		return
	}
	found := *response.JSON200
	if found.Status != nil && *found.Status == api.FunctionStatusDeleted {
		resp.State.RemoveResource(ctx)
		return
	}
	state.Name = textOf(found.Name)
	state.ClusterId = textOf(found.ClusterId)
	state.Url = textOf(found.Url)
	// The status is observed state and stays out of state (titan-ops features/terraform-provider/design.md#read-desired).
	// The configuration of the version that runs is what someone chose, so it is compared: a version deployed from
	// elsewhere shows as a diff.
	if found.RunningVersionId != nil {
		all, err := r.versions(ctx, id)
		if err != nil {
			resp.Diagnostics.AddError("Reading the function's versions failed", err.Error())
			return
		}
		for _, v := range all {
			if v.Id != nil && *v.Id == *found.RunningVersionId {
				resp.Diagnostics.Append(fillFromVersion(ctx, &state, v)...)
				break
			}
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *function) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !needsNewVersion(plan, state) {
		// Only what the API never returns changed (the file name next to an unchanged hash, or the code an imported
		// function gets): record it.
		plan.Url, plan.VersionNumber = state.Url, state.VersionNumber
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	if err := CheckCode(plan.Filename.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("filename"), "The code zip cannot be uploaded", err.Error())
		return
	}
	found, number, err := r.deploy(ctx, state.Id.ValueString(), plan)
	if err != nil {
		resp.Diagnostics.AddError("Deploying the function failed", err.Error())
		return
	}
	plan.Url = textOf(found.Url)
	plan.VersionNumber = types.Int32Value(number)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *function) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.Id.ValueString()
	// The API refuses a delete while a deploy waits (an apply interrupted, a create that timed out): wait it out first,
	// so destroy and replace work on a tainted function. Only a 404 (already gone) skips the wait; any other answer that is
	// not the function is tried again until the deadline.
	var last lastAnswer
	err := wait.Until(ctx, realClock, timeout, pollEvery, r.pollDeletable(id, &last))
	if err != nil {
		resp.Diagnostics.AddError("Waiting for the function's pending deploy failed", last.timeout(err).Error())
		return
	}
	response, err := r.client.TitanInfrastructureEndpointsFunctionDeleteFunctionEndpointWithResponse(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError("Deleting the function failed", err.Error())
		return
	}
	if response.StatusCode() == http.StatusNotFound {
		return
	}
	if response.StatusCode() != http.StatusAccepted {
		resp.Diagnostics.AddError("Deleting the function failed", api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
		return
	}
	last = lastAnswer{}
	err = wait.Until(ctx, realClock, timeout, pollEvery, r.pollGone(id, &last))
	if err != nil {
		resp.Diagnostics.AddError("Waiting for the function to be deleted failed", last.timeout(err).Error())
	}
}

func (r *function) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func textOf(value *string) types.String {
	if value == nil {
		return types.StringNull()
	}
	return types.StringValue(*value)
}
