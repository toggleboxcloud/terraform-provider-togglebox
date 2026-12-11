package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	tbx "github.com/toggleboxcloud/togglebox-go"
)

// pollInterval is how often queued operations are polled. Tests shorten it.
var pollInterval = 3 * time.Second

// opTimeout bounds one create, update or delete of everything except a VM,
// which has its own timeouts block.
const opTimeout = 10 * time.Minute

var noOuterWhitespace = stringvalidator.RegexMatches(
	regexp.MustCompile(`(?s)\A(?:[^\s\p{Z}\x00\x0b\x{0085}](?:.*[^\s\p{Z}\x00\x0b\x{0085}])?)?\z`),
	"must have no leading or trailing whitespace",
)

// base is embedded by every resource and data source for Configure.
type base struct{ *providerData }

func (b *base) configure(data any, diags *diag.Diagnostics) {
	if data == nil {
		return // called before the provider is configured
	}
	pd, ok := data.(*providerData)
	if !ok {
		diags.AddError("Unexpected provider data", fmt.Sprintf("got %T", data))
		return
	}
	b.providerData = pd
}

func (b *base) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	b.configure(req.ProviderData, &resp.Diagnostics)
}

// dsBase is base for data sources, whose Configure has a different signature.
type dsBase struct{ base }

func (b *dsBase) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	b.configure(req.ProviderData, &resp.Diagnostics)
}

// service resolves a resource's service ID: its own, else the provider's.
func (b *base) service(v types.Int64, diags *diag.Diagnostics) int {
	if !v.IsNull() && !v.IsUnknown() {
		return int(v.ValueInt64())
	}
	if b.serviceID == 0 {
		diags.AddError("Missing service ID",
			"Set service_id on the resource or the provider, or the TOGGLEBOX_SERVICE_ID environment variable.")
	}
	return int(b.serviceID)
}

func serviceIDAttribute() schema.Int64Attribute {
	return schema.Int64Attribute{
		Optional: true, Computed: true,
		MarkdownDescription: "Cloud service the object lives in. Defaults to the provider's `service_id`. Changing it replaces the object.",
		PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown(), int64planmodifier.RequiresReplace()},
	}
}

func idAttribute(what string) schema.Int64Attribute {
	return schema.Int64Attribute{
		Computed:            true,
		MarkdownDescription: what + " ID.",
		PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
	}
}

// Write-only attributes (ones the API never returns) are empty after an
// import. Filling them in from configuration must not replace the object, so
// they force replacement only when state already holds a value.
const writeOnlyNote = "Replaces the object when changed; after an import, the first apply only records it."

func replaceUnlessImportedString() planmodifier.String {
	return stringplanmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
		resp.RequiresReplace = !req.StateValue.IsNull()
	}, writeOnlyNote, writeOnlyNote)
}

func replaceUnlessImportedInt64() planmodifier.Int64 {
	return int64planmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
		resp.RequiresReplace = !req.StateValue.IsNull()
	}, writeOnlyNote, writeOnlyNote)
}

func replaceUnlessImportedMap() planmodifier.Map {
	return mapplanmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.MapRequest, resp *mapplanmodifier.RequiresReplaceIfFuncResponse) {
		resp.RequiresReplace = !req.StateValue.IsNull()
	}, writeOnlyNote, writeOnlyNote)
}

// importIDs splits an import ID of n slash-separated numbers.
func importIDs(id string, n int, form string, diags *diag.Diagnostics) []int64 {
	parts := strings.Split(id, "/")
	out := make([]int64, len(parts))
	for i, p := range parts {
		v, err := strconv.ParseInt(p, 10, 64)
		if err != nil || len(parts) != n {
			diags.AddError("Invalid import ID", fmt.Sprintf("Expected %s, got %q.", form, id))
			return nil
		}
		out[i] = v
	}
	return out
}

// apiError adds a diagnostic for a failed API call.
func apiError(diags *diag.Diagnostics, doing string, err error) {
	diags.AddError("ToggleBox API error", fmt.Sprintf("Could not %s: %s", doing, err))
}

// settle sends one queued mutation and waits for it to finish.
func (b *base) settle(ctx context.Context, service int, send func() (tbx.Operation, error)) error {
	op, err := send()
	if err != nil {
		return err
	}
	return b.client.Settle(ctx, service, op, pollInterval)
}

// retryTransport repeats a request the API turned away before admitting it:
// rate-limited (HTTP 429) or paused during a platform deploy (HTTP 503). It
// honours Retry-After, and gives the refusal back when the wait would be long
// (the rate windows are an hour) or after maxRetries.
type retryTransport struct {
	next    http.RoundTripper
	timeout time.Duration
}

const (
	maxRetries   = 20
	maxRetryWait = 2 * time.Minute
)

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func (t retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	timeout := t.timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	for attempt := 0; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(req.Context(), timeout)
		cloned := req.Clone(attemptCtx)
		if attempt > 0 && req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				cancel()
				return nil, err
			}
			cloned.Body = body
		}
		resp, err := t.next.RoundTrip(cloned)
		if err != nil {
			cancel()
			return nil, err
		}
		if (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) || attempt == maxRetries {
			resp.Body = cancelOnClose{resp.Body, cancel}
			return resp, nil
		}
		// Any other 503 may come from a gateway after the request was applied.
		if resp.StatusCode == http.StatusServiceUnavailable {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body = cancelOnClose{struct {
				io.Reader
				io.Closer
			}{bytes.NewReader(b), resp.Body}, cancel}
			if !bytes.Contains(b, []byte("admission_closed")) {
				return resp, nil
			}
		}
		wait := 10 * pollInterval
		if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && s >= 0 {
			wait = time.Duration(s) * time.Second
		}
		if wait > maxRetryWait || (req.Body != nil && req.GetBody == nil) {
			resp.Body = cancelOnClose{resp.Body, cancel}
			return resp, nil
		}
		resp.Body.Close()
		cancel()
		if pollInterval < time.Second && wait > 10*pollInterval {
			wait = 10 * pollInterval
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(wait):
		}
	}
}

// waitFor polls check until it reports done, fails, or ctx ends.
func waitFor(ctx context.Context, what string, check func() (bool, error)) error {
	for {
		done, err := check()
		if err != nil || done {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %s", what)
		case <-time.After(pollInterval):
		}
	}
}

func stringSet(ctx context.Context, values []string, diags *diag.Diagnostics) types.Set {
	if values == nil {
		values = []string{}
	}
	set, d := types.SetValueFrom(ctx, types.StringType, values)
	diags.Append(d...)
	return set
}

func int64List(ctx context.Context, values []int64, diags *diag.Diagnostics) types.List {
	if values == nil {
		values = []int64{}
	}
	list, d := types.ListValueFrom(ctx, types.Int64Type, values)
	diags.Append(d...)
	return list
}
