package service

import (
	"context"
	"encoding/json"
	"testing"

	"cerebro/internal/domain"
)

// fakeRawAPI returns a fixed success envelope for every pass-through request.
type fakeRawAPI struct {
	domain.RawAPI
}

func (f *fakeRawAPI) ExecuteRequest(method, path string, data json.RawMessage, ctx context.Context, target domain.ElasticServer) (*domain.Response, error) {
	return &domain.Response{Status: 200, Body: json.RawMessage(`{"acknowledged":true}`)}, nil
}

// fakeHistoryRepo records the trim bound passed to SaveHistory.
type fakeHistoryRepo struct {
	maxSeen []int
}

func (f *fakeHistoryRepo) AllHistory(username string) ([]domain.RestRequest, error) { return nil, nil }

func (f *fakeHistoryRepo) SaveHistory(req domain.RestRequest, max int) (string, error) {
	f.maxSeen = append(f.maxSeen, max)
	return req.MD5(), nil
}

func (f *fakeHistoryRepo) ClearHistory(username string) (int64, error) { return 0, nil }

// TestRestRequestUsesLiveHistorySize pins that rest.history.size is read per
// save: changing the provider value between requests changes the trim bound
// without rebuilding the service (i.e. it hot-reloads).
func TestRestRequestUsesLiveHistorySize(t *testing.T) {
	repo := &fakeHistoryRepo{}
	raw := &fakeRawAPI{}
	histMax := 50
	svc := NewRestService(nil, nil, raw, nil, repo, func() int { return histMax })

	req := domain.CerebroRequest{
		Target: domain.ElasticServer{Host: domain.Host{Name: "http://es:9200"}},
		Body:   json.RawMessage(`{"method":"GET","path":"/_cat/indices"}`),
	}
	if _, err := svc.Request(context.Background(), req); err != nil {
		t.Fatalf("Request: %v", err)
	}

	histMax = 5 // as if a reload changed rest.history.size
	if _, err := svc.Request(context.Background(), req); err != nil {
		t.Fatalf("Request: %v", err)
	}

	if len(repo.maxSeen) != 2 {
		t.Fatalf("SaveHistory calls = %d, want 2", len(repo.maxSeen))
	}
	if repo.maxSeen[0] != 50 || repo.maxSeen[1] != 5 {
		t.Errorf("SaveHistory maxes = %#v, want [50 5]", repo.maxSeen)
	}
}
