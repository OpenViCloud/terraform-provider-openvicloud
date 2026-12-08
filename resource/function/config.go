package function

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const latest = "latest"

var (
	positiveInteger = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
	envName         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// SecretVersion turns the version of a secret_environment entry, a string in Terraform, into what the API takes: the
// string "latest" or a positive integer (the spec gives the field no type).
func SecretVersion(text string) (any, error) {
	if text == latest {
		return latest, nil
	}
	if !positiveInteger.MatchString(text) {
		return nil, fmt.Errorf("a secret version is \"latest\" or a positive whole number, got %q", text)
	}
	number, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("a secret version is \"latest\" or a positive whole number up to %d, got %q", int32(1<<31-1), text)
	}
	return int32(number), nil
}

// EnvName is the API's rule for the name of an environment variable (also the key of secret_environment): letters,
// digits and underscores, not starting with a digit, up to 128 characters, none of the names the platform sets. It
// returns the problem, or "".
func EnvName(name string) string {
	switch {
	case len(name) == 0 || len(name) > 128:
		return "a variable name has 1 to 128 characters"
	case !envName.MatchString(name):
		return "a variable name is letters, digits and underscores, not starting with a digit"
	case strings.HasPrefix(name, "TITAN_") || name == "PORT" || name == "K_SERVICE" || name == "K_REVISION" || name == "K_CONFIGURATION":
		return "the name is reserved: names starting with TITAN_, PORT, K_SERVICE, K_REVISION and K_CONFIGURATION are set by the platform"
	}
	return ""
}

var secretRefType = map[string]attr.Type{"secret": types.StringType, "version": types.StringType}

// secretRef is one value of secret_environment.
type secretRef struct {
	Secret  types.String `tfsdk:"secret"`
	Version types.String `tfsdk:"version"`
}

func secretRefs(ctx context.Context, m types.Map) (map[string]secretRef, diag.Diagnostics) {
	refs := map[string]secretRef{}
	if m.IsNull() || m.IsUnknown() {
		return refs, nil
	}
	return refs, m.ElementsAs(ctx, &refs, false)
}

func strings_(ctx context.Context, m types.Map) (map[string]string, diag.Diagnostics) {
	values := map[string]string{}
	if m.IsNull() || m.IsUnknown() {
		return values, nil
	}
	return values, m.ElementsAs(ctx, &values, false)
}

// uploadConfig is the `config` part of an upload: the configuration of the version the model describes.
func uploadConfig(ctx context.Context, m model) (api.UploadFunctionVersionConfig, diag.Diagnostics) {
	var diags diag.Diagnostics
	env, d := strings_(ctx, m.Environment)
	diags.Append(d...)
	refs, d := secretRefs(ctx, m.SecretEnvironment)
	diags.Append(d...)
	if diags.HasError() {
		return api.UploadFunctionVersionConfig{}, diags
	}
	envBody := map[string]*string{}
	for name, value := range env {
		value := value
		envBody[name] = &value
	}
	secretsBody := map[string]*api.UploadFunctionVersionSecretConfig{}
	for name, ref := range refs {
		version, err := SecretVersion(ref.Version.ValueString())
		if err != nil {
			diags.AddError("Invalid secret_environment", name+": "+err.Error())
			continue
		}
		secret := ref.Secret.ValueString()
		secretsBody[name] = &api.UploadFunctionVersionSecretConfig{Secret: &secret, Version: version}
	}
	config := api.UploadFunctionVersionConfig{
		Runtime: m.Runtime.ValueStringPointer(), MemoryMiB: m.MemoryMib.ValueInt32Pointer(), TimeoutSeconds: m.TimeoutSeconds.ValueInt32Pointer(),
		CronTimeoutSeconds: m.CronTimeoutSeconds.ValueInt32Pointer(),
		MinInstances:       m.MinInstances.ValueInt32Pointer(), MaxInstances: m.MaxInstances.ValueInt32Pointer(),
		Env: &envBody, Secrets: &secretsBody,
	}
	if !m.Handler.IsNull() && m.Handler.ValueString() != "" {
		config.Handler = m.Handler.ValueStringPointer()
	}
	if !m.Schedule.IsNull() && m.Schedule.ValueString() != "" {
		config.Schedule = m.Schedule.ValueStringPointer()
	}
	return config, diags
}

// needsNewVersion reports whether applying plan over state uploads and deploys a version: the code changed (the hash;
// the file name when no hash is set) or any of the configuration a version carries. A state with no file name is an
// imported function: the API never returns the zip, so the configured code is only recorded, as
// titan-ops features/terraform-provider/design.md#read-desired has it for values the API never returns; for the same
// reason a planned "latest" of a secret equals the number the API resolved for that secret (it is no newer version).
func needsNewVersion(plan, state model) bool {
	imported := state.Filename.IsNull()
	secretsChanged := !plan.SecretEnvironment.Equal(state.SecretEnvironment)
	if imported && secretsChanged {
		secretsChanged = !sameSecretsOfAnImport(plan.SecretEnvironment, state.SecretEnvironment)
	}
	codeChanged := !imported && (!plan.SourceCodeHash.Equal(state.SourceCodeHash) ||
		(plan.SourceCodeHash.IsNull() && !plan.Filename.Equal(state.Filename)))
	return codeChanged ||
		!plan.Runtime.Equal(state.Runtime) || !plan.Handler.Equal(state.Handler) ||
		!plan.MemoryMib.Equal(state.MemoryMib) || !plan.TimeoutSeconds.Equal(state.TimeoutSeconds) ||
		!plan.CronTimeoutSeconds.Equal(state.CronTimeoutSeconds) ||
		!plan.MinInstances.Equal(state.MinInstances) || !plan.MaxInstances.Equal(state.MaxInstances) ||
		!plan.Schedule.Equal(state.Schedule) || !plan.Environment.Equal(state.Environment) ||
		secretsChanged
}

// sameSecretsOfAnImport compares a planned secret_environment with the one an import read: the same variables naming
// the same secrets, each version equal or planned as "latest".
func sameSecretsOfAnImport(plan, state types.Map) bool {
	if plan.IsNull() != state.IsNull() || plan.IsUnknown() || state.IsUnknown() || len(plan.Elements()) != len(state.Elements()) {
		return false
	}
	for name, value := range plan.Elements() {
		planned, ok := value.(types.Object)
		if !ok {
			return false
		}
		pinned, ok := state.Elements()[name].(types.Object)
		if !ok || !planned.Attributes()["secret"].Equal(pinned.Attributes()["secret"]) {
			return false
		}
		version := planned.Attributes()["version"]
		if !version.Equal(types.StringValue(latest)) && !version.Equal(pinned.Attributes()["version"]) {
			return false
		}
	}
	return true
}

// fillFromVersion copies into the model the configuration of the version that runs, so a change made outside
// Terraform (another version deployed with the CLI or the portal) shows as a diff and the next apply puts the
// configured one back. The code is not compared: the API gives only the zip's SHA-256 in hex, and source_code_hash is
// the customer's. A secret entry pinned to "latest" in the model stays "latest" while it names the same secret: the
// API resolves latest to a number when it uploads.
func fillFromVersion(ctx context.Context, m *model, v api.FunctionVersionQueryResult) diag.Diagnostics {
	var diags diag.Diagnostics
	if v.Runtime != nil {
		m.Runtime = types.StringValue(*v.Runtime)
	}
	// Go has no handler: an API without one never overrides a handler the model carries.
	if v.Handler != nil && *v.Handler != "" {
		m.Handler = types.StringValue(*v.Handler)
	}
	if v.MemoryMiB != nil {
		m.MemoryMib = types.Int32Value(*v.MemoryMiB)
	}
	if v.TimeoutSeconds != nil {
		m.TimeoutSeconds = types.Int32Value(*v.TimeoutSeconds)
	}
	// Unset means the version's timeout: an answer equal to it sets only what the configuration names, so an imported
	// version that differs shows it.
	if v.CronTimeoutSeconds != nil && (!m.CronTimeoutSeconds.IsNull() || (v.TimeoutSeconds != nil && *v.CronTimeoutSeconds != *v.TimeoutSeconds)) {
		m.CronTimeoutSeconds = types.Int32Value(*v.CronTimeoutSeconds)
	}
	if v.MinInstances != nil {
		m.MinInstances = types.Int32Value(*v.MinInstances)
	}
	if v.MaxInstances != nil {
		m.MaxInstances = types.Int32Value(*v.MaxInstances)
	}
	if v.Schedule != nil && *v.Schedule != "" {
		m.Schedule = types.StringValue(*v.Schedule)
	} else {
		m.Schedule = types.StringNull()
	}
	if v.Number != nil {
		m.VersionNumber = types.Int32Value(*v.Number)
	}

	env := map[string]attr.Value{}
	if v.Env != nil {
		for name, value := range *v.Env {
			env[name] = types.StringValue(value)
		}
	}
	switch {
	case len(env) > 0:
		m.Environment, _ = types.MapValue(types.StringType, env)
	case !m.Environment.IsNull() && len(m.Environment.Elements()) > 0:
		m.Environment = types.MapNull(types.StringType)
	}

	have, d := secretRefs(ctx, m.SecretEnvironment)
	diags.Append(d...)
	secrets := map[string]attr.Value{}
	if v.Secrets != nil {
		for name, ref := range *v.Secrets {
			if ref.Secret == nil {
				continue
			}
			version := latest
			if ref.Version != nil {
				version = strconv.Itoa(int(*ref.Version))
			}
			if previous, ok := have[name]; ok && previous.Secret.ValueString() == *ref.Secret {
				if previous.Version.ValueString() == latest {
					version = latest
				}
			}
			secrets[name] = types.ObjectValueMust(secretRefType, map[string]attr.Value{
				"secret": types.StringValue(*ref.Secret), "version": types.StringValue(version)})
		}
	}
	switch {
	case len(secrets) > 0:
		m.SecretEnvironment, d = types.MapValue(types.ObjectType{AttrTypes: secretRefType}, secrets)
		diags.Append(d...)
	case !m.SecretEnvironment.IsNull() && len(m.SecretEnvironment.Elements()) > 0:
		m.SecretEnvironment = types.MapNull(types.ObjectType{AttrTypes: secretRefType})
	}
	return diags
}
