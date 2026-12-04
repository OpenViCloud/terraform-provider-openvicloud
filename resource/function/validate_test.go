package function

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The schedule rule is the API's (titan-ops features/ovc-function/design.md#function-limits): five fields, one space
// between two, each `*` or numbers, ranges and steps within the bounds of the field.
func TestCronFields_AcceptsWhatTheApiAccepts_RefusesWhatItRefuses(t *testing.T) {
	accepted := []string{
		"* * * * *", "0 */2 * * 1-5", "59 23 31 12 6", "0 0 1 1 0", "0,30 8-17/2 1-31 * 0-6", "*/59 */23 */31 */12 */6",
		"5 4 * * *", "00 00 01 01 00", "1-1 * * * *",
	}
	refused := []string{
		"", " ", "a b c d e", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *", "* * * 0 *", "* * * 13 *", "0 0 * * 7",
		"*/0 * * * *", "*/60 * * * *", "*/7 * * * 7", "* * * * */7", "0\t0 * * *", "0  0 * * *", " 0 0 * * *", "0 0 * * * ", "0 0 * * *\n",
		"* * * *", "* * * * * *", "007 * * * *", "5-3 * * * *", "1-2-3 * * * *", "1,,2 * * * *", ",1 * * * *", "1/ * * * *",
		"*/ * * * *", "*-5 * * * *", "*/2/3 * * * *", "1/5/2 * * * *", "JAN * * * *", "* * * JAN *", "* * * * MON", "@hourly", "? * * * *",
		"L * * * *", "-1 * * * *", "+1 * * * *", "٣ * * * *",
	}
	check := func(s string) bool {
		var resp validator.StringResponse
		cronFields{}.ValidateString(context.Background(), validator.StringRequest{ConfigValue: types.StringValue(s)}, &resp)
		return !resp.Diagnostics.HasError()
	}
	for _, s := range accepted {
		if !check(s) {
			t.Errorf("%q is refused, the API accepts it", s)
		}
	}
	for _, s := range refused {
		if check(s) {
			t.Errorf("%q is accepted, the API refuses it", s)
		}
	}
}

// The sizes are the API's (titan-ops features/catalog/design.md#function-sizes): four, not every multiple of 128
// between 256 and 2048. 384 is a multiple of 128 inside the range and is refused by the API; so is 128, a size once.
func TestMemorySize_AcceptsTheFourSizesTheApiTakes_RefusesEveryOtherNumber(t *testing.T) {
	for _, size := range []int32{256, 512, 1024, 2048} {
		if diags := validateMemory(t, size); diags.HasError() {
			t.Errorf("%d MiB is a size the API takes, got %v", size, diags)
		}
	}
	for _, size := range []int32{-128, 0, 127, 128, 129, 200, 384, 640, 768, 1536, 1920, 2176, 4096} {
		if diags := validateMemory(t, size); !diags.HasError() {
			t.Errorf("%d MiB is not a size the API takes, but the plan accepts it", size)
		}
	}
}

func validateMemory(t *testing.T, size int32) diag.Diagnostics {
	t.Helper()
	resp := &validator.Int32Response{}
	memorySizeValidator().ValidateInt32(context.Background(), validator.Int32Request{Path: path.Root("memory_mib"), ConfigValue: types.Int32Value(size)}, resp)
	return resp.Diagnostics
}
