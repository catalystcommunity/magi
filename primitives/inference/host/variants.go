package host

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// applyVariant changes a request for a model name of Engine.Models: the
// model becomes the engine model, and the request gets the adapters of the
// variant. It returns the variant name, or "" for the base model.
func (e Engine) applyVariant(r *http.Request) (string, error) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return "", err
	}
	r.Body.Close()
	name, out, err := e.variantBody(b)
	if err != nil {
		return "", err
	}
	setBody(r, out)
	return name, nil
}

// variantBody is applyVariant on a request body.
func (e Engine) variantBody(b []byte) (string, []byte, error) {
	var req map[string]json.RawMessage
	if json.Unmarshal(b, &req) != nil {
		return "", b, nil // not JSON: the engine answers
	}
	var model string
	json.Unmarshal(req["model"], &model)
	v, ok := e.Models[model]
	if !ok {
		if _, has := req["lora"]; has {
			return "", nil, fmt.Errorf("use a model name for an adapter, not a lora field")
		}
		return "", b, nil
	}
	req["model"], _ = json.Marshal(e.Model)
	req["lora"], _ = json.Marshal(v.Lora)
	out, err := json.Marshal(req)
	return model, out, err
}

// writeModels answers GET /v1/models with the base model, the variants,
// and the agents of the host.
func (e Engine) writeModels(w http.ResponseWriter, agents []Agent) {
	type entry struct {
		Id          string `json:"id"`
		Object      string `json:"object"`
		OwnedBy     string `json:"owned_by"`
		Description string `json:"description,omitempty"`
	}
	list := []entry{{Id: e.Model, Object: "model", OwnedBy: "magi-inference", Description: e.Description}}
	for _, n := range e.names()[1:] {
		list = append(list, entry{Id: n, Object: "model", OwnedBy: "magi-inference", Description: e.Models[n].Description})
	}
	for _, a := range agents {
		list = append(list, entry{Id: a.Model, Object: "model", OwnedBy: "magi-inference", Description: a.Description})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": list})
}

// renameWriter changes the model name in a JSON answer of the engine. A
// stream (text/event-stream) passes unchanged.
type renameWriter struct {
	http.ResponseWriter
	from, to string
	buf      bytes.Buffer
	stream   bool
	decided  bool
	status   int
}

func (w *renameWriter) WriteHeader(code int) {
	w.status = code
	if w.Header().Get("Content-Type") == "text/event-stream" || code != 200 {
		w.stream = true
		w.decided = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *renameWriter) Write(p []byte) (int, error) {
	if !w.decided {
		w.decided = true
		if w.Header().Get("Content-Type") == "text/event-stream" {
			w.stream = true
		}
	}
	if w.stream {
		return w.ResponseWriter.Write(p)
	}
	return w.buf.Write(p)
}

func (w *renameWriter) Flush() {
	if w.stream {
		if f, ok := w.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// finish writes a buffered answer with the new model name.
func (w *renameWriter) finish() {
	if w.stream {
		return
	}
	b := w.buf.Bytes()
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) == nil {
		if _, ok := m["model"]; ok {
			m["model"], _ = json.Marshal(w.to)
			if nb, err := json.Marshal(m); err == nil {
				b = nb
			}
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	if w.status == 0 {
		w.status = 200
	}
	w.ResponseWriter.WriteHeader(w.status)
	w.ResponseWriter.Write(b)
}
