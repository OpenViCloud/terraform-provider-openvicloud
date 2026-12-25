package functionhostname

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
	"github.com/OpenViCloud/terraform-provider-openvicloud/wait"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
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

type functionHostname struct{ client *api.ClientWithResponses }

type model struct {
	Id          types.String `tfsdk:"id"`
	FunctionId  types.String `tfsdk:"function_id"`
	Hostname    types.String `tfsdk:"hostname"`
	Status      types.String `tfsdk:"status"`
	CnameTarget types.String `tfsdk:"cname_target"`
}

func New() resource.Resource { return &functionHostname{} }

var (
	_ resource.ResourceWithConfigure   = &functionHostname{}
	_ resource.ResourceWithImportState = &functionHostname{}
)

func (r *functionHostname) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_function_hostname"
}

// storedForm refuses at plan a hostname the API would store in another form.
type storedForm struct{}

func (storedForm) Description(ctx context.Context) string {
	return "without a space around it, in lower case, without a trailing dot"
}

func (v storedForm) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (storedForm) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if problem := CheckHostname(req.ConfigValue.ValueString()); problem != "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid hostname", problem)
	}
}

func (r *functionHostname) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	resp.Schema = schema.Schema{
		Description: "A hostname of your own (for example api.example.com) that serves an openvicloud_function. " +
			"Point it at cname_target with a CNAME record at your DNS provider; OpenViCloud then gets its certificate, and " +
			"status goes from WaitingForDns to WaitingForCertificate to Active. Create waits only until OpenViCloud has " +
			"added the hostname, not until it is Active. A tenant has at most 5 hostnames. Every change replaces the " +
			"hostname. A hostname deleted outside Terraform, or removed by OpenViCloud because it did not become Active " +
			"within 7 days, leaves the state, and the next plan adds it again.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, PlanModifiers: keep},
			"function_id": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				Description: "The function the hostname serves; it must have been deployed. A change replaces the hostname.",
			},
			"hostname": schema.StringAttribute{
				Required: true, PlanModifiers: replace, Validators: []validator.String{storedForm{}},
				Description: "The hostname, without a space around it, in lower case and without a trailing dot, e.g. api.example.com; not " +
					"ovc-run.com, openvicloud.com or a name under them. A change replaces it.",
			},
			"status": schema.StringAttribute{
				Computed: true,
				Description: "WaitingForDns (no CNAME to cname_target seen yet), WaitingForCertificate, then Active; Creating or " +
					"Deleting while a request is pending; Failed (the add gave up), NotFound (OpenViCloud no longer finds it) or Unknown (OpenViCloud could not read it).",
			},
			"cname_target": schema.StringAttribute{
				Computed: true, PlanModifiers: keep,
				Description: "The name the CNAME record of the hostname points at.",
			},
		},
	}
}

func (r *functionHostname) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

// list returns the hostnames of a function; found is false when the function itself is gone.
func (r *functionHostname) list(ctx context.Context, functionId string) (hostnames []api.FunctionHostnameQueryResult, found bool, err error) {
	response, err := r.client.TitanInfrastructureEndpointsFunctionListFunctionHostnamesEndpointWithResponse(ctx, functionId)
	if err != nil {
		return nil, false, err
	}
	if response.StatusCode() == http.StatusNotFound {
		return nil, false, nil
	}
	if response.JSON200 == nil {
		return nil, false, errors.New(api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
	}
	return *response.JSON200, true, nil
}

func (r *functionHostname) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan model
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	functionId := plan.FunctionId.ValueString()
	body := api.AddFunctionHostnameBody{Hostname: plan.Hostname.ValueString()}
	id, err := api.SendCreate(time.Sleep, func(key string) (*string, *http.Response, []byte, error) {
		params := &api.TitanInfrastructureEndpointsFunctionAddFunctionHostnameEndpointParams{IdempotencyKey: key}
		response, err := r.client.TitanInfrastructureEndpointsFunctionAddFunctionHostnameEndpointWithResponse(ctx, functionId, params, body)
		if err != nil {
			return nil, nil, nil, err
		}
		var id *string
		if response.JSON201 != nil {
			id = response.JSON201.HostnameId
		}
		return id, response.HTTPResponse, response.Body, nil
	})
	if err != nil {
		resp.Diagnostics.AddError("Adding the function hostname failed", err.Error())
		return
	}
	// The ids go into state before the wait: an add that fails later leaves a tainted resource destroy can clean up.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("function_id"), functionId)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("hostname"), body.Hostname)...)

	var created api.FunctionHostnameQueryResult
	err = wait.Until(ctx, realClock, timeout, pollEvery, func(ctx context.Context) (bool, error) {
		hostnames, found, err := r.list(ctx, functionId)
		if err != nil {
			return false, err
		}
		if !found {
			return false, errors.New("the function does not exist (any more)")
		}
		hostname := Find(hostnames, id)
		if hostname == nil {
			return false, nil
		}
		created = *hostname
		return Created(created)
	})
	if err != nil {
		resp.Diagnostics.AddError("Waiting for the function hostname failed", err.Error())
		return
	}
	fill(&plan, created)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *functionHostname) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	hostnames, found, err := r.list(ctx, state.FunctionId.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Reading the function hostname failed", err.Error())
		return
	}
	hostname := Find(hostnames, state.Id.ValueString())
	if !found || hostname == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	fill(&state, *hostname)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update is never called: every attribute the configuration sets requires replacement.
func (r *functionHostname) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError("Function hostnames do not change in place", "every attribute replaces the hostname; this is a provider bug")
}

func (r *functionHostname) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state model
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	functionId, id := state.FunctionId.ValueString(), state.Id.ValueString()
	// The API refuses a delete while the add is pending (an add that timed out here, an apply interrupted): wait it
	// out first, so destroy and replace work on a tainted hostname.
	err := wait.Until(ctx, realClock, timeout, pollEvery, func(ctx context.Context) (bool, error) {
		hostnames, found, err := r.list(ctx, functionId)
		if err != nil {
			return false, nil
		}
		if !found {
			return true, nil
		}
		return Deletable(Find(hostnames, id)), nil
	})
	if err != nil {
		resp.Diagnostics.AddError("Waiting for the function hostname's pending add failed", err.Error())
		return
	}
	response, err := r.client.TitanInfrastructureEndpointsFunctionDeleteFunctionHostnameEndpointWithResponse(ctx, functionId, id)
	if err != nil {
		resp.Diagnostics.AddError("Deleting the function hostname failed", err.Error())
		return
	}
	if response.StatusCode() == http.StatusNotFound {
		return
	}
	if response.StatusCode() != http.StatusAccepted {
		resp.Diagnostics.AddError("Deleting the function hostname failed", api.Explain(api.ProblemOf(response.HTTPResponse, response.Body)))
		return
	}
	err = wait.Until(ctx, realClock, timeout, pollEvery, func(ctx context.Context) (bool, error) {
		hostnames, found, err := r.list(ctx, functionId)
		if err != nil {
			return false, err
		}
		if !found {
			return true, nil
		}
		return Gone(Find(hostnames, id))
	})
	if err != nil {
		resp.Diagnostics.AddError("Waiting for the function hostname to be deleted failed", err.Error())
	}
}

func (r *functionHostname) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	functionId, id, ok := SplitImportId(req.ID)
	if !ok {
		resp.Diagnostics.AddError("Invalid import id", fmt.Sprintf("expected <function id>/<hostname id>, got %q", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("function_id"), functionId)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}

func fill(m *model, hostname api.FunctionHostnameQueryResult) {
	m.Id = text(hostname.Id)
	m.Hostname = text(hostname.Hostname)
	m.CnameTarget = text(hostname.CnameTarget)
	if hostname.Status == nil {
		m.Status = types.StringNull()
	} else {
		m.Status = types.StringValue(string(*hostname.Status))
	}
}

func text(value *string) types.String {
	if value == nil {
		return types.StringNull()
	}
	return types.StringValue(*value)
}
