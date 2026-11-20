package norish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Internal wraps the two internal tRPC procedures mealer uses (design
// §4.6). They are not part of norish's public API: the web app calls them
// at /api/trpc with superjson encoding, and API keys authenticate there
// because better-auth runs with enableSessionForAPIKeys. Treat every call as
// best-effort and fall back to the public API when one fails.
type Internal struct{ c *Client }

// Internal returns the internal tRPC surface of c.
func (c *Client) Internal() Internal { return Internal{c: c} }

// tRPC (v11, superjson) wraps inputs and outputs as {"json": …, "meta": …};
// mealer never sends values that need meta (dates are plain strings).
type superjsonIn struct {
	JSON any `json:"json"`
}

type trpcResponse struct {
	Result *struct {
		Data struct {
			JSON json.RawMessage `json:"json"`
		} `json:"data"`
	} `json:"result"`
	Error *struct {
		JSON struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
			Data    struct {
				Code       string `json:"code"`
				HTTPStatus int    `json:"httpStatus"`
			} `json:"data"`
		} `json:"json"`
	} `json:"error"`
}

// TRPCError is an error returned by a tRPC procedure.
type TRPCError struct {
	Procedure string
	Code      string // e.g. UNAUTHORIZED, NOT_FOUND, BAD_REQUEST
	Message   string
}

func (e *TRPCError) Error() string {
	return fmt.Sprintf("norish trpc %s: %s: %s", e.Procedure, e.Code, e.Message)
}

func (i Internal) query(ctx context.Context, proc string, input, out any) error {
	enc, err := json.Marshal(superjsonIn{JSON: input})
	if err != nil {
		return err
	}
	path := "/api/trpc/" + proc + "?input=" + url.QueryEscape(string(enc))
	return i.call(ctx, http.MethodGet, proc, path, nil, out)
}

func (i Internal) mutate(ctx context.Context, proc string, input, out any) error {
	return i.call(ctx, http.MethodPost, proc, "/api/trpc/"+proc, superjsonIn{JSON: input}, out)
}

func (i Internal) call(ctx context.Context, method, proc, path string, in, out any) error {
	var resp trpcResponse
	err := i.c.do(ctx, method, path, in, &resp)
	if err != nil {
		// tRPC errors arrive with a non-2xx status and a JSON body.
		var ae *APIError
		if errors.As(err, &ae) {
			if json.Unmarshal([]byte(ae.Body), &resp) == nil && resp.Error != nil {
				return &TRPCError{Procedure: proc, Code: resp.Error.JSON.Data.Code, Message: resp.Error.JSON.Message}
			}
		}
		return err
	}
	if resp.Error != nil {
		return &TRPCError{Procedure: proc, Code: resp.Error.JSON.Data.Code, Message: resp.Error.JSON.Message}
	}
	if resp.Result == nil {
		return fmt.Errorf("norish trpc %s: response has neither result nor error", proc)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Result.Data.JSON, out); err != nil {
		return fmt.Errorf("norish trpc %s: decode: %w", proc, err)
	}
	return nil
}

// PlannedItem is a norish planner entry (recipe or note).
type PlannedItem struct {
	ID         string  `json:"id"`
	UserID     string  `json:"userId"`
	Date       string  `json:"date"` // YYYY-MM-DD
	Slot       string  `json:"slot"` // Breakfast | Lunch | Dinner | Snack
	SortOrder  int     `json:"sortOrder"`
	ItemType   string  `json:"itemType"` // recipe | note
	RecipeID   *string `json:"recipeId"`
	Title      *string `json:"title"`
	Version    int64   `json:"version"`
	RecipeName *string `json:"recipeName"`
}

// ListPlannedItems calls calendar.listItems for the inclusive date range,
// covering every member of the key owner's household.
func (i Internal) ListPlannedItems(ctx context.Context, start, end time.Time) ([]PlannedItem, error) {
	var out []PlannedItem
	err := i.query(ctx, "calendar.listItems", map[string]string{
		"startISO": start.Format(time.DateOnly),
		"endISO":   end.Format(time.DateOnly),
	}, &out)
	return out, err
}

// UserRating is the key owner's rating of a recipe.
type UserRating struct {
	RecipeID   string `json:"recipeId"`
	UserRating *int   `json:"userRating"`
	Version    *int64 `json:"version"`
}

// GetUserRating calls ratings.getUserRating (read-only; used as the
// contract probe for the ratings router).
func (i Internal) GetUserRating(ctx context.Context, recipeID string) (*UserRating, error) {
	var out UserRating
	if err := i.query(ctx, "ratings.getUserRating", map[string]string{"recipeId": recipeID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Rate calls ratings.rate. rating is 1..5, or nil to clear. norish applies
// the rating asynchronously, so success means "accepted", not "stored".
func (i Internal) Rate(ctx context.Context, recipeID string, rating *int) error {
	if rating != nil && (*rating < 1 || *rating > 5) {
		return fmt.Errorf("rating %d out of range 1..5", *rating)
	}
	return i.mutate(ctx, "ratings.rate", map[string]any{"recipeId": recipeID, "rating": rating}, nil)
}
