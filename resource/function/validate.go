package function

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const maxHandlerLength = 128

// handlerPattern is the API's rule for a handler: dotted identifiers, at least two (file and function).
var handlerPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)+$`)

// multipleOf checks that a number is a whole number of steps (memory_mib: 128 to 2048 in steps of 128).
type multipleOf struct{ step int32 }

func (v multipleOf) Description(ctx context.Context) string {
	return fmt.Sprintf("a multiple of %d", v.step)
}

func (v multipleOf) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v multipleOf) ValidateInt32(ctx context.Context, req validator.Int32Request, resp *validator.Int32Response) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if got := req.ConfigValue.ValueInt32(); got%v.step != 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid memory",
			fmt.Sprintf("%s is not a multiple of %d: memory_mib goes in steps of %d MiB", fmt.Sprint(got), v.step, v.step))
	}
}

// handlerName checks a handler: dotted identifiers (the file's path and the function), at most 128 characters.
type handlerName struct{}

func (handlerName) Description(ctx context.Context) string {
	return "dotted identifiers such as app.handler, at most 128 characters"
}

func (v handlerName) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (handlerName) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	value := req.ConfigValue.ValueString()
	switch {
	case len(value) > maxHandlerLength:
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid handler",
			fmt.Sprintf("a handler is at most %d characters, got %d", maxHandlerLength, len(value)))
	case !handlerPattern.MatchString(value):
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid handler",
			fmt.Sprintf("%q is not a handler: the file and the function as dotted identifiers (letters, digits and underscores, not starting with a digit), for example app.handler", value))
	}
}

// cronFields checks that a schedule has five whitespace-separated fields.
type cronFields struct{}

func (cronFields) Description(ctx context.Context) string { return "a cron schedule of five fields" }

func (v cronFields) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (cronFields) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if n := len(strings.Fields(req.ConfigValue.ValueString())); n != 5 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid schedule",
			fmt.Sprintf("a schedule is a cron expression of exactly five fields (minute hour day-of-month month day-of-week), got %d", n))
	}
}

var _ resource.ResourceWithValidateConfig = &function{}

// ValidateConfig refuses a variable name that is in both environment and secret_environment: the API takes one value
// per name.
func (r *function) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var environment, secrets types.Map
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("environment"), &environment)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("secret_environment"), &secrets)...)
	if resp.Diagnostics.HasError() || environment.IsNull() || environment.IsUnknown() || secrets.IsNull() || secrets.IsUnknown() {
		return
	}
	plain := environment.Elements()
	for name := range secrets.Elements() {
		if _, both := plain[name]; both {
			resp.Diagnostics.AddAttributeError(path.Root("secret_environment").AtMapKey(name), "Variable set twice",
				fmt.Sprintf("%s is in both environment and secret_environment: a variable has one value, plain or from a secret", name))
		}
	}
}
