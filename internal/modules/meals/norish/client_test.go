package norish

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := New(Options{BaseURL: srv.URL + "/", APIKey: "k"})
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

func TestListAllRecipesPages(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("x-api-key") != "k" {
			t.Errorf("missing api key header")
		}
		if r.URL.Path != "/api/v1/recipes/search" || r.Method != http.MethodPost {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		var req SearchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Limit != MaxPageSize || req.SortMode != "dateAsc" {
			t.Errorf("req = %+v", req)
		}
		switch req.Cursor {
		case 0:
			io.WriteString(w, `{"recipes":[{"id":"a","name":"A","version":1,"servings":2,"categories":[],"tags":[]}],"total":2,"nextCursor":1}`)
		case 1:
			io.WriteString(w, `{"recipes":[{"id":"b","name":"B","version":3,"servings":2,"categories":["Dinner"],"tags":[{"name":"x"}],"averageRating":4.5,"ratingCount":2}],"total":2,"nextCursor":null}`)
		default:
			t.Fatalf("cursor %d", req.Cursor)
		}
	})
	got, complete, err := c.ListAllRecipes(context.Background())
	if err != nil || !complete {
		t.Fatalf("err=%v complete=%v", err, complete)
	}
	if len(got) != 2 || got[1].ID != "b" || *got[1].AverageRating != 4.5 || got[1].Tags[0].Name != "x" {
		t.Fatalf("got %+v", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestListAllRecipesIncompleteOnError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req SearchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Cursor == 0 {
			io.WriteString(w, `{"recipes":[{"id":"a","name":"A","version":1}],"total":2,"nextCursor":1}`)
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	got, complete, err := c.ListAllRecipes(context.Background())
	if err == nil || complete || len(got) != 1 {
		t.Fatalf("got=%d complete=%v err=%v", len(got), complete, err)
	}
}

func TestRetriesOn429(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		io.WriteString(w, `{"id":"r1","name":"Dal","version":2,"recipeIngredients":[{"id":"i","amount":200,"unit":"g","order":0,"ingredientName":"red lentils","ingredientId":"ing-1"}],"steps":[{"step":"Cook","order":0}],"tags":[],"cuisines":[{"id":"c","name":"Indian"}],"images":[]}`)
	})
	r, err := c.GetRecipe(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || r.RecipeIngredients[0].IngredientName != "red lentils" || *r.RecipeIngredients[0].IngredientID != "ing-1" {
		t.Fatalf("calls=%d r=%+v", calls.Load(), r)
	}
}

func TestNotFound(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
	})
	_, err := c.GetRecipe(context.Background(), "nope")
	if !IsNotFound(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestInternalListPlannedItems(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/trpc/calendar.listItems" {
			t.Fatalf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if got := r.URL.Query().Get("input"); got != `{"json":{"endISO":"2026-11-22","startISO":"2026-11-16"}}` {
			t.Errorf("input = %s", got)
		}
		io.WriteString(w, `{"result":{"data":{"json":[{"id":"p1","userId":"u","date":"2026-11-16","slot":"Dinner","sortOrder":0,"itemType":"recipe","recipeId":"r1","title":null,"version":1,"recipeName":"Dal","createdAt":"2026-11-10T10:00:00.000Z"}],"meta":{"values":{"0.createdAt":["Date"]}}}}}`)
	})
	start := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	items, err := c.Internal().ListPlannedItems(context.Background(), start, start.AddDate(0, 0, 6))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Slot != "Dinner" || *items[0].RecipeID != "r1" {
		t.Fatalf("items = %+v", items)
	}
}

func TestInternalErrorDecoded(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"json":{"message":"UNAUTHORIZED","code":-32001,"data":{"code":"UNAUTHORIZED","httpStatus":401,"path":"ratings.getUserRating"}}}}`)
	})
	_, err := c.Internal().GetUserRating(context.Background(), "r1")
	te, ok := err.(*TRPCError)
	if !ok || te.Code != "UNAUTHORIZED" {
		t.Fatalf("err = %#v", err)
	}
}

func TestInternalRateBody(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/api/trpc/ratings.rate" ||
			!strings.Contains(string(b), `"json":{"rating":4,"recipeId":"r1"}`) {
			t.Fatalf("%s %s %s", r.Method, r.URL.Path, b)
		}
		io.WriteString(w, `{"result":{"data":{"json":{"success":true}}}}`)
	})
	four := 4
	if err := c.Internal().Rate(context.Background(), "r1", &four); err != nil {
		t.Fatal(err)
	}
	six := 6
	if err := c.Internal().Rate(context.Background(), "r1", &six); err == nil {
		t.Fatal("want range error")
	}
}
