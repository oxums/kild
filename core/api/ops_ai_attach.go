package api

// Assistant attachments (D131): files a user adds to a message, uploaded
// first and sent by id with POST /v1/assistant/messages(/stream). Private to
// the uploader; see core/assistant/attachments.go for what each kind becomes.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/config"
)

// AssistantAttachments is the caller's attachments.
type AssistantAttachments struct {
	Items []*assistant.Attachment `json:"items"`
}

// assistantModel is the assistant's model under chain and what it takes
// (inputs nil: unknown).
func (s *Server) assistantModel(ctx context.Context, chain config.Chain) (string, []string) {
	id, caps, err := s.aiState().ai.Capabilities(ctx, chain)
	if err != nil {
		return "", nil
	}
	if sn, err := s.hostSnapshot(id); err == nil {
		s.aiPrices(ctx, sn, caps)
	}
	model := ai.SetModel.Get(s.cfg, chain)
	if model == "" {
		model = caps.DefaultModel
	}
	for _, m := range caps.Models {
		if m.Id == model {
			return model, m.Inputs
		}
	}
	return model, nil
}

func (s *Server) registerAssistantAttachments() {
	st := s.aiState()
	tags := []string{"Assistant"}
	s.mux.HandleFunc("POST /v1/assistant/attachments", s.serveAttachmentUpload)
	s.mux.HandleFunc("GET /v1/assistant/attachments/{id}/content", s.serveAttachmentContent)
	oapi := s.api.OpenAPI()
	str := &huma.Schema{Type: "string"}
	oapi.AddOperation(&huma.Operation{OperationID: "upload-assistant-attachment", Method: http.MethodPost, Path: "/v1/assistant/attachments", Tags: tags,
		Summary: "Attach a file",
		Description: "The body is the file itself (any Content-Type); `name` gives its name, whose extension says what it is (assistant.attachments.types). " +
			"Images (png, jpg, gif, webp) and PDFs go to the model natively when it reads them; text files and .docx (as its text) go into the message, or, past " +
			"assistant.attachments.inline_max_chars, as a summary the model reads on with its read_attachment tool. Send the returned id in `attachments` of " +
			"POST /v1/assistant/messages. Unsent uploads are deleted after assistant.attachments.unsent_ttl.",
		Parameters:  []*huma.Param{{Name: "name", In: "query", Required: true, Schema: str, Description: "The file name, e.g. notes.md"}},
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}},
		Responses: map[string]*huma.Response{
			"201": {Description: "The attachment", Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Ref: "#/components/schemas/Attachment"}}}},
			"413": {Description: "Over assistant.attachments.max_bytes, or your attachments are over assistant.attachments.user_max_bytes"},
			"422": {Description: "A type that can't be attached, an empty file, or content that does not match its name"}}})
	oapi.AddOperation(&huma.Operation{OperationID: "get-assistant-attachment-content", Method: http.MethodGet, Path: "/v1/assistant/attachments/{id}/content", Tags: tags,
		Summary:     "Download an attachment",
		Description: "The file: images and PDFs as uploaded; text files and .docx as the UTF-8 text the model reads. Only its uploader can fetch it.",
		Parameters:  []*huma.Param{{Name: "id", In: "path", Required: true, Schema: str}},
		Responses:   map[string]*huma.Response{"200": {Description: "The content"}, "404": {Description: "No such attachment, or it expired"}}})

	huma.Register(s.api, huma.Operation{OperationID: "list-assistant-attachments", Method: http.MethodGet, Path: "/v1/assistant/attachments", Tags: tags,
		Summary: "List your attachments", Description: "Sent and unsent, oldest first, without their content."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body AssistantAttachments }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			items, err := st.assistant.Attachments(ctx, p.User.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if items == nil {
				items = []*assistant.Attachment{}
			}
			return &struct{ Body AssistantAttachments }{AssistantAttachments{Items: items}}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-assistant-attachment", Method: http.MethodGet, Path: "/v1/assistant/attachments/{id}", Tags: tags,
		Summary: "Get an attachment", Description: "What it is, without its content (GET …/content)."},
		func(ctx context.Context, in *idPath) (*struct{ Body *assistant.Attachment }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			a, err := st.assistant.Attachment(ctx, p.User.ID, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *assistant.Attachment }{a}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "delete-assistant-attachment", Method: http.MethodDelete, Path: "/v1/assistant/attachments/{id}", Tags: tags,
		DefaultStatus: http.StatusNoContent, Summary: "Delete an attachment",
		Description: "For good. A conversation it was sent in keeps its text; the model is told the file is gone."},
		func(ctx context.Context, in *idPath) (*empty, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(st.assistant.DeleteAttachment(ctx, p.User.ID, in.ID))
		})
}

func (s *Server) serveAttachmentUpload(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	if p == nil {
		s.writeAccessErr(w, auth.ErrUnauthenticated)
		return
	}
	limit := int64(assistant.SetAttachMaxBytes.Get(s.cfg, config.Instance))
	name := r.URL.Query().Get("name")
	if r.ContentLength > limit {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "File too large",
			fmt.Sprintf("%s is %s, over the %s limit (assistant.attachments.max_bytes): attach a smaller file or a part of it, or ask an admin to raise the limit in Settings → AI.",
				name, assistant.Bytes(r.ContentLength), assistant.Bytes(limit)))
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe):
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "File too large",
			fmt.Sprintf("%s is over the %s limit (assistant.attachments.max_bytes): attach a smaller file or a part of it, or ask an admin to raise the limit in Settings → AI.", name, assistant.Bytes(limit)))
		return
	case err != nil:
		writeProblem(w, http.StatusBadRequest, "upload_failed", "Upload broke off", "The upload stopped before the whole file arrived ("+err.Error()+"): attach it again.")
		return
	}
	a, err := s.aiState().assistant.Upload(r.Context(), p.User.ID, name, data)
	if errors.Is(err, assistant.ErrTooLarge) {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Too large", err.Error())
		return
	}
	if err != nil {
		s.writeAccessErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(a)
}

func (s *Server) serveAttachmentContent(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	if p == nil {
		s.writeAccessErr(w, auth.ErrUnauthenticated)
		return
	}
	a, data, err := s.aiState().assistant.AttachmentContent(r.Context(), p.User.ID, r.PathValue("id"))
	if err != nil {
		s.writeAccessErr(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", a.MediaType)
	h.Set("X-Content-Type-Options", "nosniff")
	// User content on Kild's origin: never a document that runs script.
	h.Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; sandbox")
	h.Set("Cache-Control", "private, max-age=86400, immutable")
	disp := "inline"
	if a.Kind == assistant.KindPDF {
		disp = "attachment"
	}
	h.Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": a.Name}))
	_, _ = w.Write(data)
}
