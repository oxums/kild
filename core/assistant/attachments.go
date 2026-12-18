package assistant

// Attachments (D131): files a user adds to a message. Images and PDFs go to
// the model in the provider's own format (image and document blocks), when
// the model reads them. Text files (and .docx, as its text) go into the
// message whole while they are short (assistant.attachments.inline_max_chars);
// a longer one goes in as a manifest (name, size, line count, first lines)
// and the model reads the rest with the read_attachment tool, by line range,
// regular expression or plain search, every answer capped.
//
// An attachment is two records: its description (kind assistant.attachment,
// scope user) and its content (assistant.attachment.data, scoped to the
// attachment itself so a conversation's files load in one query). Stored
// conversations keep only references; the bytes are filled in before each
// request. Unsent uploads go after assistant.attachments.unsent_ttl, sent
// ones with their conversation or after assistant.attachments.retention.

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

// DefaultTypes are the extensions (or whole lower-case names, for files
// without one) that may be attached.
const DefaultTypes = "png,jpg,jpeg,gif,webp,pdf,docx," +
	"txt,text,md,markdown,mdx,rst,adoc,tex,log,out,csv,tsv,json,jsonl,ndjson,yaml,yml,toml,ini,cfg,conf,env,properties,xml,html,htm,css,scss,sass,less,svg," +
	"js,jsx,mjs,cjs,ts,tsx,mts,cts,vue,svelte,astro,go,mod,sum,py,pyi,rb,rs,java,kt,kts,scala,groovy,gradle,c,h,cc,cpp,hpp,cs,fs,swift,m,dart,php,pl,lua,r,jl,ex,exs,erl,hrl,clj,hs,ml,zig,nim,nix," +
	"sh,bash,zsh,fish,ps1,bat,cmd,sql,graphql,gql,proto,prisma,tf,tfvars,hcl,dockerfile,containerfile,makefile,justfile,procfile,caddyfile,diff,patch,lock,gitignore,dockerignore,editorconfig,http"

var (
	SetAttachMaxBytes = config.NewInt("assistant.attachments.max_bytes", 10<<20, config.Range(1024, 512<<20), config.UnitOf("B"), config.GroupOf("AI"),
		config.Desc("Largest attachment", "Biggest file you can attach to a message. Providers have their own limits too (Anthropic: 10 MB an image; OpenAI: 50 MB of files a request)."))
	SetAttachMaxFiles = config.NewInt("assistant.attachments.max_files", 10, config.Range(1, 100), config.GroupOf("AI"),
		config.Desc("Attachments per message", "Most files one message can carry."))
	SetAttachUserBytes = config.NewInt("assistant.attachments.user_max_bytes", 500<<20, config.Range(1<<20, 1<<40), config.UnitOf("B"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Attachment storage per person", "Total size of the attachments one person keeps (sent and unsent). Uploads past it are refused until old ones expire or their conversations are deleted."))
	SetAttachTypes = config.NewString("assistant.attachments.types", DefaultTypes, config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Attachable file types", "Extensions (comma-separated) that may be attached; a file without one is matched by its whole name (dockerfile, makefile). Images: png, jpg, jpeg, gif, webp. Documents: pdf, docx (its text). Anything else listed must be UTF-8 text."))
	SetAttachInline = config.NewInt("assistant.attachments.inline_max_chars", 20_000, config.Range(0, 2_000_000), config.UnitOf("chars"), config.GroupOf("AI"),
		config.ZeroMeans("Never inline"),
		config.Desc("Longest inlined text file", "A text file up to this many characters goes into the message whole. A longer one goes in as a summary with its first lines, and the model reads the rest with the read_attachment tool, so a big log never fills the context."))
	SetAttachPreview = config.NewInt("assistant.attachments.preview_lines", 20, config.Range(0, 500), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Lines shown of a large file", "First lines of a text file too long to inline that the model sees in its summary."))
	SetReadMaxLines = config.NewInt("assistant.attachments.read_max_lines", 400, config.Range(10, 100_000), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("read_attachment: lines per read", "Most lines one read_attachment call returns; the model asks again from where it stopped."))
	SetReadMaxChars = config.NewInt("assistant.attachments.read_max_chars", 24_000, config.Range(1000, 1_000_000), config.UnitOf("chars"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("read_attachment: characters per read", "Most characters one read_attachment call returns, whatever the line count."))
	SetReadMaxMatches = config.NewInt("assistant.attachments.read_max_matches", 50, config.Range(1, 10_000), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("read_attachment: matches per search", "Most matching lines one regex or search returns (each with its context lines)."))
	SetReadLineChars = config.NewInt("assistant.attachments.line_max_chars", 2000, config.Range(80, 1_000_000), config.UnitOf("chars"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("read_attachment: longest line", "Longer lines are cut in read_attachment answers (minified files have very long lines)."))
	SetReadMaxContext = config.NewInt("assistant.attachments.read_max_context", 20, config.Range(0, 1000), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("read_attachment: context lines", "Most lines of context the model may ask for around each match."))
	SetAttachRetention = config.NewDuration("assistant.attachments.retention", 30*24*time.Hour, config.UnitOf("ms"), config.Range(0, 3650*86_400_000), config.StepOf(3_600_000),
		config.ZeroMeans("As long as the conversation"), config.GroupOf("AI"),
		config.Desc("Keep attachments for", "Sent attachments are deleted this long after upload (and always with their conversation). The conversation keeps its text; the model is told the file is gone."))
	SetAttachUnsent = config.NewDuration("assistant.attachments.unsent_ttl", 24*time.Hour, config.UnitOf("ms"), config.Range(60_000, 365*86_400_000), config.StepOf(60_000),
		config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Keep unsent attachments for", "Files uploaded but never sent (the composer was closed, the message dropped) are deleted after this long."))
)

// Record kinds of attachments.
const (
	RecordAttachment     = "assistant.attachment"      // the description, scope user
	RecordAttachmentData = "assistant.attachment.data" // the content, scope "attachment" (its own id)
)

// Kinds of attachment.
const (
	KindImage = "image"
	KindPDF   = "pdf"
	KindText  = "text"
)

// ReadTool is the tool that reads a large text attachment.
const ReadTool = "read_attachment"

// Attachment is one uploaded file.
type Attachment struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Kind           string    `json:"kind" enum:"image,pdf,text" doc:"image and pdf go to the model natively; text (and .docx, as its text) as text."`
	MediaType      string    `json:"mediaType" doc:"image/png, application/pdf, text/plain…"`
	Size           int64     `json:"size" doc:"Bytes uploaded."`
	Lines          int       `json:"lines,omitempty" doc:"Text: its line count."`
	Chars          int       `json:"chars,omitempty" doc:"Text: its length in characters."`
	Inline         bool      `json:"inline,omitempty" doc:"Text: short enough to go into the message whole; a longer one the model reads with read_attachment."`
	ConversationID string    `json:"conversationId,omitempty" doc:"The conversation it was sent in; empty: not sent yet."`
	CreatedAt      time.Time `json:"createdAt"`
	userID         string
}

type attachmentData struct {
	Data []byte `json:"data,omitempty"` // images and PDFs (base64 in JSON)
	Text string `json:"text,omitempty"` // text, .docx as its text
}

func newAttachmentID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return fmt.Sprintf("att_%x", b)
}

var imageTypes = map[string]bool{"png": true, "jpg": true, "jpeg": true, "gif": true, "webp": true}

// typeOf is the lower-case extension of name, or the whole name without one.
func typeOf(name string) string {
	base := strings.ToLower(path.Base(strings.ReplaceAll(name, "\\", "/")))
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		return base[i+1:]
	}
	return strings.TrimPrefix(base, ".")
}

// Allowed reports whether name's type is in assistant.attachments.types.
func Allowed(cfg *config.Resolver, name string) bool {
	t := typeOf(name)
	for _, a := range strings.Split(SetAttachTypes.Get(cfg, config.Instance), ",") {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(a), "."), t) && t != "" {
			return true
		}
	}
	return false
}

// classify works out what a file is and what is kept of it.
func classify(cfg *config.Resolver, name string, data []byte) (*Attachment, *attachmentData, error) {
	t := typeOf(name)
	if !Allowed(cfg, name) {
		return nil, nil, fmt.Errorf("%w: %s can't be attached: .%s files are not in assistant.attachments.types. Attach an image (png, jpg, gif, webp), a PDF, a Word document (.docx) or a text file, or ask an admin to add .%s to assistant.attachments.types in Settings → AI", store.ErrInvalid, name, t, t)
	}
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("%w: %s is empty: there is nothing to send. Check that the file saved, then attach it again", store.ErrInvalid, name)
	}
	a := &Attachment{Name: name, Size: int64(len(data))}
	if imageTypes[t] {
		got := http.DetectContentType(data)
		if !slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, got) {
			return nil, nil, fmt.Errorf("%w: %s is named like an image but its content is %s, which models can't read. Export it again as PNG, JPEG, GIF or WebP", store.ErrInvalid, name, got)
		}
		a.Kind, a.MediaType = KindImage, got
		return a, &attachmentData{Data: data}, nil
	}
	switch t {
	case "pdf":
		if !bytes.HasPrefix(data, []byte("%PDF-")) {
			return nil, nil, fmt.Errorf("%w: %s is not a PDF (it does not start with %%PDF-): export or download it again", store.ErrInvalid, name)
		}
		a.Kind, a.MediaType = KindPDF, "application/pdf"
		return a, &attachmentData{Data: data}, nil
	case "docx":
		text, err := docxText(data)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: the text of %s could not be read (%v): save it again as .docx from Word (not .doc), or as PDF or text", store.ErrInvalid, name, err)
		}
		return textAttachment(cfg, a, text), &attachmentData{Text: text}, nil
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, nil, fmt.Errorf("%w: %s is not UTF-8 text (it holds binary data), so the model can't read it. Convert it to UTF-8 text, or attach it as a PDF", store.ErrInvalid, name)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	return textAttachment(cfg, a, text), &attachmentData{Text: text}, nil
}

func textAttachment(cfg *config.Resolver, a *Attachment, text string) *Attachment {
	a.Kind, a.MediaType = KindText, "text/plain; charset=utf-8"
	a.Lines, a.Chars = len(lines(text)), utf8.RuneCountInString(text)
	a.Inline = a.Chars <= SetAttachInline.Get(cfg, config.Instance)
	return a
}

// lines splits text into lines (a last newline ends the last line).
func lines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// docxText is the text of a .docx: word/document.xml's runs, one line per paragraph.
func docxText(data []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", errors.New("it is not a zip archive, as .docx files are")
	}
	for _, f := range zr.File {
		if f.Name != "word/document.xml" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		defer func() { _ = rc.Close() }()
		var sb strings.Builder
		dec := xml.NewDecoder(io.LimitReader(rc, 256<<20))
		inText := false
		for {
			tok, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
			switch t := tok.(type) {
			case xml.StartElement:
				switch t.Name.Local {
				case "t":
					inText = true
				case "tab":
					sb.WriteByte('\t')
				case "br", "cr":
					sb.WriteByte('\n')
				}
			case xml.EndElement:
				switch t.Name.Local {
				case "t":
					inText = false
				case "p":
					sb.WriteByte('\n')
				}
			case xml.CharData:
				if inText {
					sb.Write(t)
				}
			}
		}
		return sb.String(), nil
	}
	return "", errors.New("it has no word/document.xml")
}

func attachmentOf(r *store.Record) (*Attachment, error) {
	var a Attachment
	if err := json.Unmarshal(r.Data, &a); err != nil {
		return nil, err
	}
	a.userID = r.ScopeID
	return &a, nil
}

func (s *Service) putAttachment(ctx context.Context, ops store.Ops, a *Attachment) error {
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return ops.PutRecord(ctx, &store.Record{Kind: RecordAttachment, ID: a.ID, Scope: "user", ScopeID: a.userID, Data: data})
}

// Attachments lists userID's attachments (one query a page).
func (s *Service) Attachments(ctx context.Context, userID string) ([]*Attachment, error) {
	var out []*Attachment
	f := store.RecordFilter{Kind: RecordAttachment, Scope: "user", ScopeIDs: []string{userID}}
	page := store.Page{Limit: 1000}
	for {
		list, err := s.Store.ListRecords(ctx, f, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			if a, err := attachmentOf(r); err == nil {
				out = append(out, a)
			}
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// ErrTooLarge is a file or a person's attachments over their limit (413).
var ErrTooLarge = errors.New("too large")

// ErrAttachmentNotFound says an attachment is gone.
var ErrAttachmentNotFound = fmt.Errorf("%w: no such attachment (it was deleted, or expired: assistant.attachments.retention)", store.ErrNotFound)

// Attachment loads one of userID's attachments.
func (s *Service) Attachment(ctx context.Context, userID, id string) (*Attachment, error) {
	r, err := s.Store.GetRecord(ctx, RecordAttachment, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrAttachmentNotFound
	}
	if err != nil {
		return nil, err
	}
	a, err := attachmentOf(r)
	if err != nil {
		return nil, err
	}
	if a.userID != userID { // attachments are private
		return nil, ErrAttachmentNotFound
	}
	return a, nil
}

// AttachmentContent is an attachment with its content: the file's bytes, or
// for text (and .docx) its UTF-8 text.
func (s *Service) AttachmentContent(ctx context.Context, userID, id string) (*Attachment, []byte, error) {
	a, err := s.Attachment(ctx, userID, id)
	if err != nil {
		return nil, nil, err
	}
	d, err := s.contents(ctx, []string{id})
	if err != nil {
		return nil, nil, err
	}
	c, ok := d[id]
	if !ok {
		return nil, nil, ErrAttachmentNotFound
	}
	if a.Kind == KindText {
		return a, []byte(c.Text), nil
	}
	return a, c.Data, nil
}

// contents loads the content of several attachments in one query a page.
func (s *Service) contents(ctx context.Context, ids []string) (map[string]*attachmentData, error) {
	out := map[string]*attachmentData{}
	if len(ids) == 0 {
		return out, nil
	}
	f := store.RecordFilter{Kind: RecordAttachmentData, Scope: "attachment", ScopeIDs: ids}
	page := store.Page{Limit: 100}
	for {
		list, err := s.Store.ListRecords(ctx, f, page)
		if err != nil {
			return nil, err
		}
		for _, r := range list.Items {
			var d attachmentData
			if json.Unmarshal(r.Data, &d) == nil {
				out[r.ID] = &d
			}
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// Upload stores a file userID attaches. Expired uploads go first.
func (s *Service) Upload(ctx context.Context, userID, name string, data []byte) (*Attachment, error) {
	name = strings.TrimSpace(path.Base(strings.ReplaceAll(name, "\\", "/")))
	if name == "" || name == "." || name == "/" {
		return nil, fmt.Errorf("%w: the file has no name: pass it as ?name=… (the extension says what it is)", store.ErrInvalid)
	}
	if r := []rune(name); len(r) > 200 {
		name = string(r[:200])
	}
	if limit := SetAttachMaxBytes.Get(s.Config, config.Instance); len(data) > limit {
		return nil, fmt.Errorf("%w: %s is %s, over the %s limit (assistant.attachments.max_bytes): attach a smaller file or a part of it, or ask an admin to raise the limit in Settings → AI", ErrTooLarge, name, Bytes(int64(len(data))), Bytes(int64(limit)))
	}
	a, d, err := classify(s.Config, name, data)
	if err != nil {
		return nil, err
	}
	kept, err := s.pruneAttachments(ctx, userID)
	if err != nil {
		return nil, err
	}
	if quota := int64(SetAttachUserBytes.Get(s.Config, config.Instance)); kept+a.Size > quota {
		return nil, fmt.Errorf("%w: your attachments already take %s of the %s each person may keep (assistant.attachments.user_max_bytes): delete conversations with large files, wait for old ones to expire (assistant.attachments.retention), or ask an admin to raise the limit", ErrTooLarge, Bytes(kept), Bytes(quota))
	}
	a.ID, a.CreatedAt, a.userID = newAttachmentID(), time.Now().UTC(), userID
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	err = s.Store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.PutRecord(ctx, &store.Record{Kind: RecordAttachmentData, ID: a.ID, Scope: "attachment", ScopeID: a.ID, Data: raw}); err != nil {
			return err
		}
		return s.putAttachment(ctx, tx, a)
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

// DeleteAttachment deletes one of userID's attachments. A conversation it was
// sent in keeps its text; the model is told the file is gone.
func (s *Service) DeleteAttachment(ctx context.Context, userID, id string) error {
	if _, err := s.Attachment(ctx, userID, id); err != nil {
		return err
	}
	return s.dropAttachments(ctx, []string{id})
}

func (s *Service) dropAttachments(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.Store.Tx(ctx, func(tx store.Tx) error {
		for _, id := range ids {
			for _, kind := range []string{RecordAttachmentData, RecordAttachment} {
				if err := tx.DeleteRecord(ctx, kind, id); err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
		}
		return nil
	})
}

// pruneAttachments deletes userID's expired attachments and returns the
// bytes the rest take.
func (s *Service) pruneAttachments(ctx context.Context, userID string) (int64, error) {
	all, err := s.Attachments(ctx, userID)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	keep, unsent := SetAttachRetention.Get(s.Config, config.Instance), SetAttachUnsent.Get(s.Config, config.Instance)
	var drop []string
	var kept int64
	for _, a := range all {
		age := now.Sub(a.CreatedAt)
		if (a.ConversationID == "" && age > unsent) || (a.ConversationID != "" && keep > 0 && age > keep) {
			drop = append(drop, a.ID)
			continue
		}
		kept += a.Size
	}
	return kept, s.dropAttachments(ctx, drop)
}

// dropConversationAttachments deletes the attachments sent in conversation id.
func (s *Service) dropConversationAttachments(ctx context.Context, userID, id string) {
	all, err := s.Attachments(ctx, userID)
	if err != nil {
		s.Log.Warn("assistant attachments", "err", err)
		return
	}
	var drop []string
	for _, a := range all {
		if a.ConversationID == id {
			drop = append(drop, a.ID)
		}
	}
	if err := s.dropAttachments(ctx, drop); err != nil {
		s.Log.Warn("assistant attachments", "err", err)
	}
}

// Bytes writes a size the short way: 12 B, 3.4 KB, 10 MB.
func Bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/(1<<30)), ".0") + " GB"
	case n >= 1<<20:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/(1<<20)), ".0") + " MB"
	case n >= 1<<10:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/(1<<10)), ".0") + " KB"
	}
	return fmt.Sprintf("%d B", n)
}

// attach checks the attachments of a message and builds their blocks.
// inputs is what the model takes (nil: unknown, then images and PDFs are
// sent and the provider says if it can't read them).
func (s *Service) attach(ctx context.Context, userID, convID string, ids []string, model string, inputs []string) ([]*Attachment, []*aiv1.Block, error) {
	if len(ids) == 0 {
		return nil, nil, nil
	}
	if most := SetAttachMaxFiles.Get(s.Config, config.Instance); len(ids) > most {
		return nil, nil, fmt.Errorf("%w: a message can carry %d attachments (assistant.attachments.max_files) and this one has %d: send the rest in a follow-up message", store.ErrInvalid, most, len(ids))
	}
	all, err := s.Attachments(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	byID := map[string]*Attachment{}
	for _, a := range all {
		byID[a.ID] = a
	}
	var out []*Attachment
	var textIDs []string
	for _, id := range ids {
		a := byID[id]
		if a == nil {
			return nil, nil, fmt.Errorf("%w: attachment %s is gone (deleted, or unsent for longer than assistant.attachments.unsent_ttl): remove it from the message and attach the file again", store.ErrInvalid, id)
		}
		if a.ConversationID != "" && a.ConversationID != convID {
			return nil, nil, fmt.Errorf("%w: %s was sent in another conversation: attach the file again here", store.ErrInvalid, a.Name)
		}
		if slices.ContainsFunc(out, func(x *Attachment) bool { return x.ID == id }) {
			continue
		}
		if need := map[string]string{KindImage: "image", KindPDF: "pdf"}[a.Kind]; need != "" && len(inputs) > 0 && !slices.Contains(inputs, need) {
			what := map[string]string{KindImage: "images", KindPDF: "PDFs"}[a.Kind]
			return nil, nil, fmt.Errorf("%w: %s can't be sent: model %s does not read %s. Pick a model that does in Settings → AI (ai.model; the model list marks them), or remove it from the message", store.ErrInvalid, a.Name, model, what)
		}
		out = append(out, a)
		if a.Kind == KindText {
			textIDs = append(textIDs, id)
		}
	}
	texts, err := s.contents(ctx, textIDs)
	if err != nil {
		return nil, nil, err
	}
	inlineMax := SetAttachInline.Get(s.Config, config.Instance)
	var blocks []*aiv1.Block
	for _, a := range out {
		switch a.Kind {
		case KindImage:
			blocks = append(blocks, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_IMAGE, Id: a.ID, Name: a.Name, MediaType: a.MediaType})
		case KindPDF:
			blocks = append(blocks, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_DOCUMENT, Id: a.ID, Name: a.Name, MediaType: a.MediaType})
		default:
			d := texts[a.ID]
			if d == nil {
				return nil, nil, fmt.Errorf("%w: the content of %s is gone: attach the file again", store.ErrInvalid, a.Name)
			}
			a.Inline = a.Chars <= inlineMax
			blocks = append(blocks, &aiv1.Block{Type: aiv1.BlockType_BLOCK_TYPE_TEXT, Text: textBlock(a, d.Text, SetAttachPreview.Get(s.Config, config.Instance))})
		}
	}
	return out, blocks, nil
}

// attachTag starts every attachment's text block; ViewOf leaves them out.
const attachTag = "<attachment "

func textBlock(a *Attachment, text string, preview int) string {
	head := fmt.Sprintf(`%sid=%q name=%q lines="%d" chars="%d"`, attachTag, a.ID, a.Name, a.Lines, a.Chars)
	if a.Inline {
		return head + ">\n" + strings.TrimSuffix(text, "\n") + "\n</attachment>"
	}
	ls := lines(text)
	n := min(preview, len(ls))
	var sb strings.Builder
	sb.WriteString(head + ` inlined="false">` + "\n")
	fmt.Fprintf(&sb, "This file is too long to include (%s, %d lines). Its first %d lines:\n", Bytes(a.Size), a.Lines, n)
	for i := range n {
		sb.WriteString(ls[i] + "\n")
	}
	fmt.Fprintf(&sb, "</attachment>\nRead the rest with %s (id %q): a line range, a regex or a plain search.", ReadTool, a.ID)
	return sb.String()
}

// readToolDef is read_attachment's definition.
func readToolDef(maxLines, maxMatches, maxContext int) *aiv1.Tool {
	schema := fmt.Sprintf(`{"type":"object","properties":{`+
		`"id":{"type":"string","description":"The attachment's id, from its <attachment> tag."},`+
		`"start_line":{"type":"integer","minimum":1,"description":"First line to read (1-based). Default 1."},`+
		`"end_line":{"type":"integer","minimum":1,"description":"Last line to read, inclusive. Default: start_line + %[1]d - 1 (one read returns at most %[1]d lines)."},`+
		`"regex":{"type":"string","description":"Return only lines matching this regular expression (RE2 syntax, e.g. (?i)error|warn), with context lines; searches start_line–end_line when given, else the whole file."},`+
		`"search":{"type":"string","description":"Like regex, but plain text matched case-insensitively."},`+
		`"context":{"type":"integer","minimum":0,"maximum":%[3]d,"description":"Lines of context before and after each match. Default 2."},`+
		`"max_matches":{"type":"integer","minimum":1,"maximum":%[2]d,"description":"Most matches to return. Default and most: %[2]d."}`+
		`},"required":["id"],"additionalProperties":false}`, maxLines, maxMatches, maxContext)
	return &aiv1.Tool{Name: ReadTool, InputSchema: []byte(schema),
		Description: "Reads a text file the user attached that was too long to include in their message: a range of lines, or the lines matching a regex or a plain search, numbered. " +
			"Answers are capped; when cut, the answer says where to continue. Prefer a search to find the part you need, then read around it."}
}

type readArgs struct {
	ID         string `json:"id"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	Regex      string `json:"regex"`
	Search     string `json:"search"`
	Context    *int   `json:"context"`
	MaxMatches int    `json:"max_matches"`
}

// readLimits are the caps of one read.
type readLimits struct{ lines, chars, matches, lineChars, context int }

func (s *Service) readLimits() readLimits {
	in := config.Instance
	return readLimits{SetReadMaxLines.Get(s.Config, in), SetReadMaxChars.Get(s.Config, in), SetReadMaxMatches.Get(s.Config, in),
		SetReadLineChars.Get(s.Config, in), SetReadMaxContext.Get(s.Config, in)}
}

// read runs read_attachment for conversation c.
func (s *Service) read(ctx context.Context, c *Conversation, input []byte) (string, bool) {
	var in readArgs
	if err := json.Unmarshal(input, &in); err != nil {
		return fmt.Sprintf("The input is not valid (%v): pass {\"id\": \"att_…\"} with start_line/end_line, regex or search.", err), true
	}
	var a *Attachment
	for _, list := range c.Attachments {
		for _, x := range list {
			if x.ID == in.ID {
				a = x
			}
		}
	}
	if a == nil {
		return fmt.Sprintf("No attachment %q in this conversation: use the id from an <attachment> tag.", in.ID), true
	}
	if a.Kind != KindText {
		return fmt.Sprintf("%s is a %s, which you were given whole: there is nothing more to read.", a.Name, a.Kind), true
	}
	d, err := s.contents(ctx, []string{a.ID})
	if err != nil {
		return "Could not load the attachment: " + err.Error(), true
	}
	if d[a.ID] == nil {
		return fmt.Sprintf("%s is no longer available: it was deleted or expired (assistant.attachments.retention). Ask the user to attach it again.", a.Name), true
	}
	return readText(a.Name, d[a.ID].Text, in, s.readLimits())
}

// readText answers one read_attachment call on text.
func readText(name, text string, in readArgs, lim readLimits) (string, bool) {
	ls := lines(text)
	total := len(ls)
	if total == 0 {
		return name + " is empty.", false
	}
	start := max(in.StartLine, 1)
	if start > total {
		return fmt.Sprintf("%s has %d lines; start_line %d is past its end.", name, total, start), true
	}
	end := in.EndLine
	pattern := in.Regex != "" || in.Search != ""
	if end <= 0 || end > total {
		end = total
		if !pattern {
			end = min(total, start+lim.lines-1)
		}
	}
	if end < start {
		return fmt.Sprintf("end_line %d is before start_line %d.", end, start), true
	}
	line := func(i int) string {
		l := strings.TrimSuffix(ls[i-1], "\r")
		if r := []rune(l); len(r) > lim.lineChars {
			l = string(r[:lim.lineChars]) + fmt.Sprintf(" … (line cut at %d characters)", lim.lineChars)
		}
		return fmt.Sprintf("%6d\t%s\n", i, l)
	}
	var sb strings.Builder
	if !pattern {
		if end-start+1 > lim.lines {
			end = start + lim.lines - 1
		}
		var body strings.Builder
		last := start - 1
		for i := start; i <= end; i++ {
			l := line(i)
			if body.Len()+len(l) > lim.chars && i > start {
				break
			}
			body.WriteString(l)
			last = i
		}
		fmt.Fprintf(&sb, "%s, lines %d–%d of %d:\n%s", name, start, last, total, body.String())
		if last < total {
			fmt.Fprintf(&sb, "… %d more lines: read on with start_line %d.", total-last, last+1)
		}
		return sb.String(), false
	}
	var re *regexp.Regexp
	var err error
	what := ""
	if in.Regex != "" {
		re, err = regexp.Compile(in.Regex)
		if err != nil {
			return fmt.Sprintf("The regex does not compile (%v): it is RE2 syntax (no lookarounds or backreferences); use search for plain text.", err), true
		}
		what = "/" + in.Regex + "/"
	} else {
		re = regexp.MustCompile("(?i)" + regexp.QuoteMeta(in.Search))
		what = fmt.Sprintf("%q", in.Search)
	}
	ctxLines := 2
	if in.Context != nil {
		ctxLines = min(max(*in.Context, 0), lim.context)
	}
	maxMatches := lim.matches
	if in.MaxMatches > 0 {
		maxMatches = min(in.MaxMatches, lim.matches)
	}
	var hits []int
	more := 0
	for i := start; i <= end; i++ {
		if re.MatchString(ls[i-1]) {
			if len(hits) < maxMatches {
				hits = append(hits, i)
			} else {
				more++
			}
		}
	}
	scope := ""
	if start > 1 || end < total {
		scope = fmt.Sprintf(" in lines %d–%d", start, end)
	}
	if len(hits) == 0 {
		return fmt.Sprintf("No line of %s (%d lines) matches %s%s.", name, total, what, scope), false
	}
	fmt.Fprintf(&sb, "%s: %d matching lines of %s%s (%d lines of context):\n", name, len(hits)+more, what, scope, ctxLines)
	shown, prev, cut := 0, 0, false
	for _, h := range hits {
		from, to := max(h-ctxLines, 1, prev+1), min(h+ctxLines, total)
		if prev > 0 && from > prev+1 {
			sb.WriteString("--\n")
		}
		for i := from; i <= to; i++ {
			l := line(i)
			if sb.Len()+len(l) > lim.chars {
				cut = true
				break
			}
			sb.WriteString(l)
			prev = i
		}
		if cut {
			break
		}
		shown++
	}
	switch {
	case cut:
		fmt.Fprintf(&sb, "… cut at %d characters after %d of the matches: narrow the search, lower context, or pass start_line %d to go on.", lim.chars, shown, prev+1)
	case more > 0:
		fmt.Fprintf(&sb, "… %d more matches not shown: narrow the search, or pass start_line %d to go on.", more, hits[len(hits)-1]+1)
	}
	return sb.String(), false
}
