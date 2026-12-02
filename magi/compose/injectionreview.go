package compose

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
)

const (
	injectionKind = "injection-review"
)

// injectionRecord is the body of an injection detection record.
type injectionRecord struct {
	Owner string  `json:"owner"`
	Text  string  `json:"text"`
	Host  string  `json:"host"`
	Task  string  `json:"task"`
	Score float64 `json:"score"`
	Ms    uint64  `json:"ms"`
}

// recordInjection records a prompt injection detection as a record in the
// artifact store. It returns early when owner is empty. On error it logs
// a warning but does not fail.
func (s *System) recordInjection(ctx context.Context, owner, text, host, task string, score float64) {
	if owner == "" {
		return
	}
	rec := injectionRecord{Owner: owner, Text: text, Host: host, Task: task, Score: score, Ms: nowMs()}
	b, err := json.Marshal(rec)
	if err != nil {
		s.Log.Warn("injection review: marshal", "err", err)
		return
	}
	_, err = s.Artifacts.Put(s.AsService(ctx), artifactsapi.PutRequest{
		MediaType: "application/json",
		Body:      b,
		Labels:    map[string]string{injectionKind: owner},
	})
	if err != nil {
		s.Log.Warn("injection review: could not record detection", "owner", owner, "err", err)
	}
}

// injectionToAPI converts an injectionRecord to an InjectionDetection with
// the given artifact digest as the id.
func injectionToAPI(digest string, rec injectionRecord) magiapi.InjectionDetection {
	return magiapi.InjectionDetection{
		Id:    digest,
		Text:  rec.Text,
		Score: rec.Score,
		AtMs:  rec.Ms,
		Host:  rec.Host,
		Task:  rec.Task,
	}
}

// ListInjectionDetections returns all prompt injection detections for the
// caller, newest first.
func (m *Service) ListInjectionDetections(ctx context.Context, req magiapi.ListInjectionDetectionsRequest) (magiapi.ListInjectionDetectionsResponse, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.ListInjectionDetectionsResponse{}, err
	}
	var detections []magiapi.InjectionDetection
	err = listRecords(ctx, m.S, injectionKind, func(art artifactsapi.Artifact, b []byte) {
		var rec injectionRecord
		if json.Unmarshal(b, &rec) != nil {
			return
		}
		// Only include records for this caller.
		if rec.Owner != caller.Subject {
			return
		}
		// Skip dismissed records.
		if art.Labels["dismissed"] == "true" {
			return
		}
		detections = append(detections, injectionToAPI(art.Digest, rec))
	})
	if err != nil {
		return magiapi.ListInjectionDetectionsResponse{}, err
	}
	// Sort newest first.
	sort.Slice(detections, func(i, j int) bool {
		return detections[i].AtMs > detections[j].AtMs
	})
	if detections == nil {
		detections = []magiapi.InjectionDetection{}
	}
	return magiapi.ListInjectionDetectionsResponse{Detections: detections}, nil
}

// DismissInjectionDetection removes a detection from the caller's list.
func (m *Service) DismissInjectionDetection(ctx context.Context, req magiapi.DismissInjectionDetectionRequest) (magiapi.InjectionDetection, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.InjectionDetection{}, err
	}
	// Get the artifact by digest.
	resp, err := m.S.Artifacts.Get(m.S.AsService(ctx), artifactsapi.GetRequest{Digest: req.Id})
	if err != nil {
		return magiapi.InjectionDetection{}, err
	}
	if resp.Artifact.Labels == nil || resp.Artifact.Labels[injectionKind] != caller.Subject {
		return magiapi.InjectionDetection{}, rpc.NotFound("injection detection %s not found", req.Id)
	}
	// Mark as dismissed by adding a label.
	labels := make(map[string]string, len(resp.Artifact.Labels)+1)
	for k, v := range resp.Artifact.Labels {
		labels[k] = v
	}
	labels["dismissed"] = "true"
	_, err = m.S.Artifacts.Put(m.S.AsService(ctx), artifactsapi.PutRequest{
		MediaType: resp.Artifact.MediaType,
		Body:      resp.Body,
		Labels:    labels,
	})
	if err != nil {
		return magiapi.InjectionDetection{}, err
	}
	// Parse the record to return it.
	var rec injectionRecord
	if json.Unmarshal(resp.Body, &rec) != nil {
		return magiapi.InjectionDetection{}, nil
	}
	return injectionToAPI(req.Id, rec), nil
}
