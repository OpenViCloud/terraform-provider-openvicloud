package function

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
	"github.com/OpenViCloud/terraform-provider-openvicloud/wait"
)

// lastAnswer keeps what the last poll of a wait saw while it went on (an error, a status): a wait that times out
// says what the API last said, not only that it timed out.
type lastAnswer struct{ note string }

func (l *lastAnswer) set(format string, args ...any) { l.note = fmt.Sprintf(format, args...) }

// timeout adds the last answer to the error of a wait that ran out of time; any other error stays as it is.
func (l *lastAnswer) timeout(err error) error {
	if errors.Is(err, wait.ErrTimeout) && l.note != "" {
		return fmt.Errorf("%w (the last answer: %s)", err, l.note)
	}
	return err
}

// pollDeployable is the check that waits until the API takes a deploy. A function that does not exist ends the wait
// at once; any other failed read is tried again.
func (r *function) pollDeployable(id string, last *lastAnswer) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		found, code, err := r.get(ctx, id)
		if code == http.StatusNotFound {
			return false, errors.New("the function does not exist (any more)")
		}
		if err != nil {
			last.set("%v", err)
			return false, nil
		}
		last.set("the function is %s", statusOf(*found))
		return Deployable(*found)
	}
}

// pollDeployed is the check that waits until versionId runs; it fills found with the function as the API last showed it.
func (r *function) pollDeployed(id, versionId string, found **api.FunctionQueryResult, last *lastAnswer) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		current, code, err := r.get(ctx, id)
		if code == http.StatusNotFound {
			return false, errors.New("the function does not exist (any more)")
		}
		if err != nil {
			last.set("%v", err)
			return false, nil
		}
		*found = current
		last.set("the function is %s", statusOf(*current))
		return Deployed(*current, versionId)
	}
}

// pollDeletable is the check that waits until the API takes a delete. Only a 404 (the function is gone) lets the
// delete go ahead without that; any other answer that is not the function (a 5xx, a 401) is tried again.
func (r *function) pollDeletable(id string, last *lastAnswer) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		found, code, err := r.get(ctx, id)
		if code == http.StatusNotFound {
			return true, nil
		}
		if err != nil {
			last.set("%v", err)
			return false, nil
		}
		last.set("the function is %s", statusOf(*found))
		return Deletable(*found), nil
	}
}

// pollGone is the check that waits until a delete went through.
func (r *function) pollGone(id string, last *lastAnswer) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		found, code, err := r.get(ctx, id)
		if code == http.StatusNotFound {
			return true, nil
		}
		if err != nil {
			last.set("%v", err)
			return false, nil
		}
		last.set("the function is %s", statusOf(*found))
		return Gone(code, found)
	}
}

func statusOf(f api.FunctionQueryResult) string {
	if f.Status == nil {
		return "without a status"
	}
	return string(*f.Status)
}
