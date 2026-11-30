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
			fmt.Sprintf("%d is not a multiple of %d: memory_mib goes in steps of %d MiB", got, v.step, v.step))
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

// scheduleFields are the bounds of the five fields of a schedule, in order: minute, hour, day of month, month, day of
// week (0 is Sunday; 7 is refused). The API's rule, copied: titan-ops features/ovc-function/design.md#function-limits.
var scheduleFields = [5]struct{ min, max int }{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}}

// isASchedule is the API's rule for a schedule: exactly five fields with one space between two (no leading or
// trailing space, no tab), only the characters 0-9 * , / -, each field `*` or a comma list of numbers and ranges `a-b`
// within its bounds, either with an optional `/step` of 1 up to the field's maximum. Numbers have one or two digits.
// No names (JAN, MON), no macros (@hourly), no `?`, `L`, `W` or `#`.
func isASchedule(schedule string) bool {
	fields := strings.Split(schedule, " ")
	if len(fields) != len(scheduleFields) {
		return false
	}
	for i, field := range fields {
		if !isAScheduleField(field, scheduleFields[i].min, scheduleFields[i].max) {
			return false
		}
	}
	return true
}

func isAScheduleField(field string, min, max int) bool {
	body := field
	if slash := strings.IndexByte(field, '/'); slash >= 0 {
		step, ok := scheduleNumber(field[slash+1:])
		if !ok || step < 1 || step > max {
			return false
		}
		body = field[:slash]
	}
	if body == "*" {
		return true
	}
	for _, item := range strings.Split(body, ",") {
		if !isAScheduleItem(item, min, max) {
			return false
		}
	}
	return true
}

func isAScheduleItem(item string, min, max int) bool {
	ends := strings.Split(item, "-")
	switch len(ends) {
	case 1:
		value, ok := scheduleNumber(ends[0])
		return ok && value >= min && value <= max
	case 2:
		from, okFrom := scheduleNumber(ends[0])
		to, okTo := scheduleNumber(ends[1])
		return okFrom && okTo && from >= min && to <= max && from <= to
	}
	return false
}

// scheduleNumber reads one or two ASCII digits: 007 is not a minute.
func scheduleNumber(text string) (int, bool) {
	if len(text) < 1 || len(text) > 2 {
		return 0, false
	}
	value := 0
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, false
		}
		value = value*10 + int(c-'0')
	}
	return value, true
}

// cronFields checks a schedule with the API's rule, so a schedule it would refuse fails at plan.
type cronFields struct{}

func (cronFields) Description(ctx context.Context) string {
	return "a cron schedule of five fields separated by one space (minute hour day-of-month month day-of-week)"
}

func (v cronFields) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (cronFields) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	value := req.ConfigValue.ValueString()
	if isASchedule(value) {
		return
	}
	resp.Diagnostics.AddAttributeError(req.Path, "Invalid schedule",
		fmt.Sprintf("%q is not a schedule: five cron fields in UTC (minute 0-59, hour 0-23, day of month 1-31, month 1-12, day of week 0-6), "+
			"separated by one space, each * or numbers, ranges (a-b), lists (a,b) and steps (*/n, a-b/n) of one or two digits; no names or macros", value))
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
