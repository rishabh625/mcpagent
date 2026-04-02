package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	speech "cloud.google.com/go/speech/apiv2"
	"cloud.google.com/go/speech/apiv2/speechpb"
	"github.com/google/uuid"
	"github.com/joho/godotenv"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type AddWebsiteParams struct {
	Website    string `json:"website" jsonschema:"Website to include (domain or URL)"`
	ExactMatch bool   `json:"exact_match,omitempty" jsonschema:"If true, attempt an exact match instead of including all pages under the pattern"`
}

type SearchParams struct {
	DataStore string `json:"data_store" jsonschema:"One of: clients-documents, client-websites, allproduct-documentation, product-website, all"`
	Query     string `json:"query" jsonschema:"Search query"`
	PageSize  int32  `json:"page_size,omitempty" jsonschema:"Max results (1-50, default 10)"`
	Filter    string `json:"filter,omitempty" jsonschema:"Optional filter expression"`
}

type ScientificBriefingParams struct {
	Client  string `json:"client" jsonschema:"Client name"`
	Product string `json:"product" jsonschema:"Product name"`
}

type CRMSyncMeetingParams struct {
	CRM              string `json:"crm" jsonschema:"CRM to sync to (only: hubspot)"`
	ObjectType       string `json:"object_type" jsonschema:"CRM object type: contact, company, deal, ticket"`
	ObjectID         string `json:"object_id" jsonschema:"CRM record ID to attach the meeting note to"`
	ClientName       string `json:"client_name,omitempty" jsonschema:"Optional client name (used for CRM notes)"`
	DealSize         string `json:"deal_size,omitempty" jsonschema:"Optional deal size (numeric). If object_type=deal, this is written to HubSpot deal amount."`
	Requirements     string `json:"requirements,omitempty" jsonschema:"Optional key client requirements (plain text)"`
	RequirementsJSON string `json:"requirements_json,omitempty" jsonschema:"Optional key requirements as JSON (string)"`
	MeetingTitle     string `json:"meeting_title,omitempty" jsonschema:"Optional meeting title"`
	TimestampISO     string `json:"timestamp_iso,omitempty" jsonschema:"Optional ISO timestamp for the note (defaults to now)"`
	Transcript       string `json:"transcript" jsonschema:"Meeting transcript text"`
	Summary          string `json:"summary,omitempty" jsonschema:"Optional meeting summary"`
	VoiceScript      string `json:"voice_script,omitempty" jsonschema:"Optional voice-ready summary script"`
	ActionItemsJSON  string `json:"action_items_json,omitempty" jsonschema:"Optional JSON array of action items"`
}

type PingParams struct {
	Message string `json:"message,omitempty" jsonschema:"Optional message"`
}

type HubSpotMCPCallToolParams struct {
	ToolName      string `json:"tool_name" jsonschema:"Remote HubSpot MCP tool name to call"`
	ArgumentsJSON string `json:"arguments_json,omitempty" jsonschema:"JSON object string for arguments (optional)"`
}

func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
	}, nil, nil
}

func textResult(s string) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: s}},
	}, nil, nil
}

func newMCPLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

type bearerAuthRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (rt bearerAuthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	r2 := req.Clone(req.Context())
	r2.Header = req.Header.Clone()
	if tok := strings.TrimSpace(rt.token); tok != "" {
		r2.Header.Set("Authorization", "Bearer "+tok)
	}
	return base.RoundTrip(r2)
}

func hubspotMCPConnect(ctx context.Context) (*mcp.ClientSession, func(), error) {
	token := strings.TrimSpace(os.Getenv("HUBSPOT_MCP_ACCESS_TOKEN"))
	if token == "" {
		return nil, nil, fmt.Errorf("missing env var HUBSPOT_MCP_ACCESS_TOKEN")
	}
	endpoint := strings.TrimSpace(os.Getenv("HUBSPOT_MCP_URL"))
	if endpoint == "" {
		endpoint = "https://mcp.hubspot.com/"
	}
	httpClient := &http.Client{
		Timeout:   60 * time.Second,
		Transport: bearerAuthRoundTripper{token: token, base: http.DefaultTransport},
	}
	t := &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           httpClient,
		MaxRetries:           1,
		DisableStandaloneSSE: true,
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "pathfinder-hubspot-mcp-proxy", Version: "1.0"}, nil)
	s, err := c.Connect(ctx, t, nil)
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = s.Close() }
	return s, cleanup, nil
}

func hubspotRequest(ctx context.Context, method string, path string, token string, body any) (*http.Response, []byte, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		r = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.hubapi.com"+path, r)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pathfinder-mcp/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	return resp, out, nil
}

type hubspotAssociationType struct {
	Category string
	TypeID   int
}

func hubspotObjectTypePlural(objectType string) string {
	t := strings.ToLower(strings.TrimSpace(objectType))
	switch t {
	case "contact", "contacts":
		return "contacts"
	case "company", "companies":
		return "companies"
	case "deal", "deals":
		return "deals"
	case "ticket", "tickets":
		return "tickets"
	default:
		if t == "" {
			return ""
		}
		if strings.HasSuffix(t, "s") {
			return t
		}
		return t + "s"
	}
}

func hubspotNoteAssociationType(ctx context.Context, token string, toObjectType string) (hubspotAssociationType, error) {
	resp, b, err := hubspotRequest(ctx, http.MethodGet, "/crm/v4/associations/notes/"+url.PathEscape(toObjectType)+"/labels", token, nil)
	if err != nil {
		return hubspotAssociationType{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return hubspotAssociationType{}, fmt.Errorf("hubspot labels: status=%s body=%s", resp.Status, string(b))
	}
	var parsed struct {
		Results []struct {
			Category string `json:"category"`
			TypeID   int    `json:"typeId"`
			Label    any    `json:"label"`
		} `json:"results"`
	}
	if err := json.Unmarshal(b, &parsed); err != nil {
		return hubspotAssociationType{}, fmt.Errorf("hubspot labels decode: %w", err)
	}
	preferCategories := []string{"HUBSPOT_DEFINED", "INTEGRATOR_DEFINED", "USER_DEFINED"}
	for _, cat := range preferCategories {
		for _, r := range parsed.Results {
			if strings.EqualFold(r.Category, cat) && r.TypeID != 0 {
				return hubspotAssociationType{Category: strings.ToUpper(strings.TrimSpace(r.Category)), TypeID: r.TypeID}, nil
			}
		}
	}
	for _, r := range parsed.Results {
		if r.TypeID != 0 {
			cat := strings.ToUpper(strings.TrimSpace(r.Category))
			if cat == "" {
				cat = "HUBSPOT_DEFINED"
			}
			return hubspotAssociationType{Category: cat, TypeID: r.TypeID}, nil
		}
	}
	return hubspotAssociationType{}, fmt.Errorf("hubspot labels: no association type id found")
}

func buildMeetingNoteBody(params CRMSyncMeetingParams) string {
	var b strings.Builder
	if t := strings.TrimSpace(params.MeetingTitle); t != "" {
		b.WriteString("Meeting: " + t + "\n\n")
	}
	if s := strings.TrimSpace(params.ClientName); s != "" {
		b.WriteString("Client\n")
		b.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(params.DealSize); s != "" {
		b.WriteString("Deal Size\n")
		b.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(params.Summary); s != "" {
		b.WriteString("Summary\n")
		b.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(params.VoiceScript); s != "" {
		b.WriteString("Voice Script\n")
		b.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(params.Requirements); s != "" {
		b.WriteString("Client Requirements\n")
		b.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(params.RequirementsJSON); s != "" {
		b.WriteString("Client Requirements (JSON)\n")
		b.WriteString(s + "\n\n")
	}
	if s := strings.TrimSpace(params.ActionItemsJSON); s != "" {
		b.WriteString("Action Items (JSON)\n")
		b.WriteString(s + "\n\n")
	}
	return b.String()
}

func transcriptBucket() string {
	b := strings.TrimSpace(os.Getenv("TRANSCRIPTS_BUCKET"))
	if b == "" {
		b = "pathfinder-docs"
	}
	return b
}

func uploadTranscriptToGCS(ctx context.Context, uploader *GCSUploader, cfg Config, objectBaseName string, transcript string) (string, error) {
	transcript = strings.TrimSpace(transcript)
	if transcript == "" {
		return "", nil
	}
	return uploader.UploadBytes(
		ctx,
		transcriptBucket(),
		filepath.Join(cfg.GCSObjectPrefix, "meeting-transcripts"),
		objectBaseName+".txt",
		"text/plain; charset=utf-8",
		[]byte(transcript),
	)
}

func syncMeetingToHubSpot(ctx context.Context, uploader *GCSUploader, cfg Config, params CRMSyncMeetingParams) (map[string]any, error) {
	token := strings.TrimSpace(os.Getenv("HUBSPOT_ACCESS_TOKEN"))
	if token == "" {
		return nil, fmt.Errorf("missing env var HUBSPOT_ACCESS_TOKEN")
	}
	toType := strings.ToLower(strings.TrimSpace(params.ObjectType))
	if toType == "" {
		return nil, fmt.Errorf("object_type is required")
	}
	toObjectType := hubspotObjectTypePlural(toType)
	if toObjectType == "" {
		return nil, fmt.Errorf("object_type is required")
	}
	toIDStr := strings.TrimSpace(params.ObjectID)
	if toIDStr == "" {
		return nil, fmt.Errorf("object_id is required")
	}
	toID, err := strconv.ParseInt(toIDStr, 10, 64)
	if err != nil || toID <= 0 {
		return nil, fmt.Errorf("object_id must be a positive integer")
	}
	if strings.TrimSpace(params.Transcript) == "" && strings.TrimSpace(params.Summary) == "" && strings.TrimSpace(params.VoiceScript) == "" {
		return nil, fmt.Errorf("transcript is required (or provide summary/voice_script)")
	}

	ts := strings.TrimSpace(params.TimestampISO)
	if ts == "" {
		ts = time.Now().UTC().Format(time.RFC3339)
	}

	assocType, err := hubspotNoteAssociationType(ctx, token, toObjectType)
	if err != nil {
		return nil, err
	}

	gcsObjectBase := StableDocumentID("meeting", toType, toIDStr, ts)
	gcsURI, err := uploadTranscriptToGCS(ctx, uploader, cfg, gcsObjectBase, params.Transcript)
	if err != nil {
		return nil, err
	}
	var dealAmountUpdateError any
	if strings.TrimSpace(params.DealSize) != "" && toObjectType == "deals" {
		if err := hubspotUpdateDealAmount(ctx, token, toID, params.DealSize); err != nil {
			dealAmountUpdateError = err.Error()
		}
	}

	createdNotes := make([]map[string]any, 0, 4)
	body := buildMeetingNoteBody(params)
	if gcsURI != "" {
		body += "Transcript (stored)\n" + gcsURI + "\n\n"
	}
	if tr := strings.TrimSpace(params.Transcript); tr != "" {
		body += "Transcript\n[See additional transcript note parts below]\n"
	}

	first, assocErr, err := createHubSpotNote(ctx, token, ts, body, toObjectType, toID, assocType)
	if err != nil {
		return nil, err
	}
	createdNotes = append(createdNotes, first)

	if tr := strings.TrimSpace(params.Transcript); tr != "" {
		chunks := splitTextIntoChunks(tr, 60000)
		for i, chunk := range chunks {
			partTitle := fmt.Sprintf("Transcript (Part %d/%d)", i+1, len(chunks))
			partBody := partTitle + "\n\n" + chunk
			n, partAssocErr, err := createHubSpotNote(ctx, token, ts, partBody, toObjectType, toID, assocType)
			if err != nil {
				return nil, err
			}
			createdNotes = append(createdNotes, n)
			if assocErr == nil && partAssocErr != nil {
				assocErr = partAssocErr
			}
		}
	}

	return map[string]any{
		"crm":                      "hubspot",
		"transcript_gcs_uri":       gcsURI,
		"hubspot_notes":            createdNotes,
		"association_error":        assocErr,
		"deal_amount_update_error": dealAmountUpdateError,
		"partial_results":          assocErr != nil || dealAmountUpdateError != nil,
		"attached_to": map[string]any{
			"object_type": toType,
			"object_id":   toID,
		},
	}, nil
}

func splitTextIntoChunks(s string, maxChars int) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	if maxChars <= 0 {
		maxChars = 60000
	}
	if len(s) <= maxChars {
		return []string{s}
	}
	chunks := make([]string, 0, (len(s)/maxChars)+1)
	rest := s
	for len(rest) > 0 {
		if len(rest) <= maxChars {
			chunks = append(chunks, rest)
			break
		}
		cut := maxChars
		window := rest[:cut]
		if idx := strings.LastIndex(window, "\n"); idx >= maxChars/2 {
			cut = idx
		}
		chunk := strings.TrimSpace(rest[:cut])
		if chunk == "" {
			chunk = strings.TrimSpace(rest[:maxChars])
			cut = maxChars
		}
		chunks = append(chunks, chunk)
		rest = strings.TrimLeft(rest[cut:], "\n")
	}
	return chunks
}

func createHubSpotNote(ctx context.Context, token string, ts string, noteBody string, toObjectType string, toID int64, assocType hubspotAssociationType) (map[string]any, any, error) {
	payload := map[string]any{
		"properties": map[string]any{
			"hs_timestamp": ts,
			"hs_note_body": noteBody,
		},
		"associations": []map[string]any{
			{
				"to": map[string]any{"id": strconv.FormatInt(toID, 10)},
				"types": []map[string]any{
					{
						"associationCategory": assocType.Category,
						"associationTypeId":   assocType.TypeID,
					},
				},
			},
		},
	}
	resp, b, err := hubspotRequest(ctx, http.MethodPost, "/crm/v3/objects/notes", token, payload)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		note, assocErr := createHubSpotNoteWithoutAssociation(ctx, token, ts, noteBody)
		if assocErr != nil {
			return nil, nil, fmt.Errorf("hubspot create note: status=%s body=%s", resp.Status, string(b))
		}
		noteID := fmt.Sprint(note["id"])
		if noteID != "" {
			assocResp, assocBody, assocReqErr := hubspotRequest(
				ctx,
				http.MethodPut,
				"/crm/v4/objects/notes/"+url.PathEscape(noteID)+"/associations/"+url.PathEscape(toObjectType)+"/"+strconv.FormatInt(toID, 10)+"/"+strconv.Itoa(assocType.TypeID),
				token,
				nil,
			)
			if assocReqErr != nil {
				return note, map[string]any{
					"status":     "warning",
					"message":    assocReqErr.Error(),
					"objectType": toObjectType,
					"objectId":   toID,
					"assocType":  assocType,
				}, nil
			}
			if assocResp.StatusCode < 200 || assocResp.StatusCode >= 300 {
				return note, map[string]any{
					"status":     "warning",
					"message":    fmt.Sprintf("hubspot associate note: status=%s body=%s", assocResp.Status, string(assocBody)),
					"objectType": toObjectType,
					"objectId":   toID,
					"assocType":  assocType,
				}, nil
			}
		}
		note["association_recovered"] = true
		return note, map[string]any{
			"status":     "warning",
			"message":    fmt.Sprintf("hubspot create note associations rejected at create-time; created note and associated via v4"),
			"objectType": toObjectType,
			"objectId":   toID,
			"assocType":  assocType,
		}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, nil, fmt.Errorf("hubspot create note decode: %w", err)
	}
	return out, nil, nil
}

func createHubSpotNoteWithoutAssociation(ctx context.Context, token string, ts string, noteBody string) (map[string]any, error) {
	payload := map[string]any{
		"properties": map[string]any{
			"hs_timestamp": ts,
			"hs_note_body": noteBody,
		},
	}
	resp, b, err := hubspotRequest(ctx, http.MethodPost, "/crm/v3/objects/notes", token, payload)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("hubspot create note (no assoc): status=%s body=%s", resp.Status, string(b))
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("hubspot create note (no assoc) decode: %w", err)
	}
	return out, nil
}

func hubspotUpdateDealAmount(ctx context.Context, token string, dealID int64, amount string) error {
	amount = strings.TrimSpace(amount)
	if amount == "" {
		return nil
	}
	if _, err := strconv.ParseFloat(amount, 64); err != nil {
		return fmt.Errorf("deal_size must be numeric: %w", err)
	}
	payload := map[string]any{
		"properties": map[string]any{
			"amount": amount,
		},
	}
	resp, b, err := hubspotRequest(ctx, http.MethodPatch, "/crm/v3/objects/deals/"+strconv.FormatInt(dealID, 10), token, payload)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("hubspot update deal: status=%s body=%s", resp.Status, string(b))
	}
	return nil
}

type sttJob struct {
	ID               string `json:"id"`
	Status           string `json:"status"`
	CreatedAt        string `json:"created_at"`
	LanguageCode     string `json:"language_code"`
	AudioGCSURI      string `json:"audio_gcs_uri,omitempty"`
	Transcript       string `json:"transcript,omitempty"`
	TranscriptGCSURI string `json:"transcript_gcs_uri,omitempty"`
	Error            string `json:"error,omitempty"`
}

type sttJobStore struct {
	mu   sync.RWMutex
	jobs map[string]*sttJob
}

func newSTTJobStore() *sttJobStore {
	return &sttJobStore{jobs: map[string]*sttJob{}}
}

func (s *sttJobStore) put(j *sttJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[j.ID] = j
}

func (s *sttJobStore) get(id string) (*sttJob, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j, ok := s.jobs[id]
	return j, ok
}

func sttLocation(cfg Config) string {
	loc := strings.TrimSpace(os.Getenv("STT_LOCATION"))
	if loc != "" {
		return loc
	}
	loc = strings.TrimSpace(cfg.Location)
	if loc != "" {
		return loc
	}
	return "global"
}

func sttRecognizer(cfg Config) string {
	return fmt.Sprintf("projects/%s/locations/%s/recognizers/_", cfg.ProjectID, sttLocation(cfg))
}

func extractInlineTranscript(resp *speechpb.BatchRecognizeResponse) string {
	if resp == nil {
		return ""
	}
	var parts []string
	for _, fr := range resp.GetResults() {
		inline := fr.GetInlineResult()
		if inline == nil {
			continue
		}
		tr := inline.GetTranscript()
		if tr == nil {
			continue
		}
		for _, r := range tr.GetResults() {
			for _, alt := range r.GetAlternatives() {
				t := strings.TrimSpace(alt.GetTranscript())
				if t != "" {
					parts = append(parts, t)
				}
				break
			}
		}
	}
	return strings.Join(parts, "\n")
}

func startSpeechToTextJob(ctx context.Context, store *sttJobStore, uploader *GCSUploader, cfg Config, audioBytes []byte, audioContentType string, languageCode string) (*sttJob, error) {
	languageCode = strings.TrimSpace(languageCode)
	if languageCode == "" {
		languageCode = "en-US"
	}
	jobID := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339)

	audioObjectBase := StableDocumentID("meeting-audio", jobID, now, fmt.Sprintf("%d", len(audioBytes)))
	audioURI, err := uploader.UploadBytes(
		ctx,
		transcriptBucket(),
		filepath.Join(cfg.GCSObjectPrefix, "meeting-audio"),
		audioObjectBase+".webm",
		audioContentType,
		audioBytes,
	)
	if err != nil {
		return nil, err
	}

	job := &sttJob{
		ID:           jobID,
		Status:       "running",
		CreatedAt:    now,
		LanguageCode: languageCode,
		AudioGCSURI:  audioURI,
	}
	store.put(job)

	go func() {
		ctx2, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		defer cancel()

		client, err := speech.NewClient(ctx2)
		if err != nil {
			store.put(&sttJob{ID: jobID, Status: "error", CreatedAt: now, LanguageCode: languageCode, AudioGCSURI: audioURI, Error: err.Error()})
			return
		}
		defer func() { _ = client.Close() }()

		req := &speechpb.BatchRecognizeRequest{
			Recognizer: sttRecognizer(cfg),
			Config: &speechpb.RecognitionConfig{
				DecodingConfig: &speechpb.RecognitionConfig_AutoDecodingConfig{
					AutoDecodingConfig: &speechpb.AutoDetectDecodingConfig{},
				},
				Model:         "latest_long",
				LanguageCodes: []string{languageCode},
				Features: &speechpb.RecognitionFeatures{
					EnableAutomaticPunctuation: true,
				},
			},
			Files: []*speechpb.BatchRecognizeFileMetadata{
				{
					AudioSource: &speechpb.BatchRecognizeFileMetadata_Uri{Uri: audioURI},
				},
			},
			RecognitionOutputConfig: &speechpb.RecognitionOutputConfig{
				Output: &speechpb.RecognitionOutputConfig_InlineResponseConfig{
					InlineResponseConfig: &speechpb.InlineOutputConfig{},
				},
			},
		}

		op, err := client.BatchRecognize(ctx2, req)
		if err != nil {
			store.put(&sttJob{ID: jobID, Status: "error", CreatedAt: now, LanguageCode: languageCode, AudioGCSURI: audioURI, Error: err.Error()})
			return
		}
		resp, err := op.Wait(ctx2)
		if err != nil {
			store.put(&sttJob{ID: jobID, Status: "error", CreatedAt: now, LanguageCode: languageCode, AudioGCSURI: audioURI, Error: err.Error()})
			return
		}
		transcript := extractInlineTranscript(resp)
		if strings.TrimSpace(transcript) == "" {
			store.put(&sttJob{ID: jobID, Status: "error", CreatedAt: now, LanguageCode: languageCode, AudioGCSURI: audioURI, Error: "empty transcript"})
			return
		}

		transcriptObjectBase := StableDocumentID("meeting-transcript", jobID, now, fmt.Sprintf("%d", len(transcript)))
		gcsURI, err := uploadTranscriptToGCS(context.Background(), uploader, cfg, transcriptObjectBase, transcript)
		if err != nil {
			store.put(&sttJob{ID: jobID, Status: "error", CreatedAt: now, LanguageCode: languageCode, AudioGCSURI: audioURI, Error: err.Error()})
			return
		}

		store.put(&sttJob{
			ID:               jobID,
			Status:           "done",
			CreatedAt:        now,
			LanguageCode:     languageCode,
			AudioGCSURI:      audioURI,
			Transcript:       transcript,
			TranscriptGCSURI: gcsURI,
		})
	}()

	return job, nil
}

func main() {
	_ = godotenv.Load()

	cfg, err := LoadConfig()
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()

	vertex, err := NewVertexAISearch(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = vertex.Close() }()

	uploader, err := NewGCSUploader(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = uploader.Close() }()

	sttStore := newSTTJobStore()

	server := mcp.NewServer(
		&mcp.Implementation{Name: "pathfinder-vertex-search", Version: "1.0.0"},
		&mcp.ServerOptions{Logger: newMCPLogger()},
	)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "Ping",
		Description: "Quickly checks if the connection is active and working properly.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params PingParams) (*mcp.CallToolResult, any, error) {
		return jsonResult(map[string]any{
			"ok":      true,
			"message": params.Message,
		})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "Hello",
		Description: "Greeting that confirms you are successfully connected to the system.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params map[string]any) (*mcp.CallToolResult, any, error) {
		return textResult("Hey,I amm AI sales companion, What would you like me to do")
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "available_tools",
		Description: "List all tool calls exposed by this MCP server (name + description).",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params map[string]any) (*mcp.CallToolResult, any, error) {
		return jsonResult([]map[string]any{
			{"name": "Hello", "description": "Greeting that confirms you are successfully connected to the system."},
			{"name": "Ping", "description": "Quickly checks if the connection is active and working properly."},
			{"name": "HubSpot_MCP_List_Tools", "description": "List read-only tools available from HubSpot's remote MCP server (requires HUBSPOT_MCP_ACCESS_TOKEN)."},
			{"name": "HubSpot_MCP_Call_Tool", "description": "Call a read-only tool on HubSpot's remote MCP server (requires HUBSPOT_MCP_ACCESS_TOKEN)."},
			{"name": "Add_Client_Website", "description": "Add a specific client's website so the system can start tracking and learning from their online content."},
			{"name": "Add_Product_Website", "description": "Add a product-related website to the system to keep your product knowledge base up to date."},
			{"name": "Vertex_Ai_Search", "description": "Ask a question to find specific answers or insights across all your saved client and product information."},
			{"name": "Upload_Client_Document", "description": "Upload a file (like a contract or brief) to keep all your client's important documents in one searchable place."},
			{"name": "Upload_Product_Document", "description": "Upload product guides, brochures, or manuals to help the system answer detailed product questions."},
			{"name": "Create_Scientific_Briefing", "description": "Create a scientific, statistical pre-call briefing prompt using RAG from client/product docs and websites."},
			{"name": "Sync_Meeting_To_CRM", "description": "Sync a meeting transcript into a CRM record and store the transcript in GCS."},
		})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "HubSpot_MCP_List_Tools",
		Description: "List available tools from HubSpot's remote MCP server (read-only). Requires HUBSPOT_MCP_ACCESS_TOKEN.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params map[string]any) (*mcp.CallToolResult, any, error) {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		s, cleanup, err := hubspotMCPConnect(cctx)
		if err != nil {
			return nil, nil, err
		}
		defer cleanup()
		res, err := s.ListTools(cctx, nil)
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "HubSpot_MCP_Call_Tool",
		Description: "Call a specific read-only tool on HubSpot's remote MCP server. Requires HUBSPOT_MCP_ACCESS_TOKEN.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params HubSpotMCPCallToolParams) (*mcp.CallToolResult, any, error) {
		toolName := strings.TrimSpace(params.ToolName)
		if toolName == "" {
			return nil, nil, fmt.Errorf("tool_name is required")
		}
		args := map[string]any{}
		if s := strings.TrimSpace(params.ArgumentsJSON); s != "" {
			if err := json.Unmarshal([]byte(s), &args); err != nil {
				return nil, nil, fmt.Errorf("arguments_json must be a JSON object string: %w", err)
			}
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		sess, cleanup, err := hubspotMCPConnect(cctx)
		if err != nil {
			return nil, nil, err
		}
		defer cleanup()
		res, err := sess.CallTool(cctx, &mcp.CallToolParams{
			Name:      toolName,
			Arguments: args,
		})
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(res)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "Add_Client_Website",
		Description: "Add a specific client's website so the system can start tracking and learning from their online content.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params AddWebsiteParams) (*mcp.CallToolResult, any, error) {
		pattern, err := normalizeWebsitePattern(params.Website)
		if err != nil {
			return nil, nil, err
		}
		out, err := vertex.EnsureTargetSiteInclude(ctx, cfg.ClientWebsitesDataStoreID, pattern, params.ExactMatch)
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(out)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "Add_Product_Website",
		Description: "Add a product-related website to the system to keep your product knowledge base up to date.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params AddWebsiteParams) (*mcp.CallToolResult, any, error) {
		pattern, err := normalizeWebsitePattern(params.Website)
		if err != nil {
			return nil, nil, err
		}
		out, err := vertex.EnsureTargetSiteInclude(ctx, cfg.ProductWebsitesDataStoreID, pattern, params.ExactMatch)
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(out)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "Vertex_Ai_Search",
		Description: "Ask a question to find specific answers or insights across all your saved client and product information.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params SearchParams) (*mcp.CallToolResult, any, error) {
		if strings.TrimSpace(cfg.EngineID) != "" {
			searchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()

			out, err := vertex.Search(searchCtx, "", cfg.EngineServingConfigID, params.Query, params.PageSize, params.Filter)
			if err != nil {
				return nil, nil, err
			}
			answerPrompt := strings.Join([]string{
				"You are answering a user question using only the provided RAG search results (from a Vertex AI Search engine).",
				"",
				"Rules:",
				"- Use citations per claim using the result URI or document_name, like: [source: <uri-or-document_name>].",
				"- Prefer chunk_content, extractive_segments, and snippets for quoting exact requirements.",
				"- If the exact requirement is not present, say so and propose 3 follow-up keyword queries to run.",
				"",
				"Task:",
				"- Provide the most relevant answer to the user's query.",
			}, "\n")
			return jsonResult(map[string]any{
				"query":          params.Query,
				"engine_id":      cfg.EngineID,
				"serving_config": cfg.EngineServingConfigID,
				"rag":            out,
				"answer_prompt":  answerPrompt,
			})
		}

		ds := strings.TrimSpace(strings.ToLower(params.DataStore))
		if ds == "" {
			ds = "all"
		}

		if ds != "all" {
			dataStoreID, err := resolveDataStoreID(cfg, ds)
			if err != nil {
				return nil, nil, err
			}
			out, err := vertex.Search(ctx, dataStoreID, cfg.ServingConfigID, params.Query, params.PageSize, params.Filter)
			if err != nil {
				return nil, nil, err
			}
			return jsonResult(out)
		}

		searchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()

		errors := map[string]any{}
		safeSearch := func(label string, dataStoreID string) SearchOutput {
			out, err := vertex.Search(searchCtx, dataStoreID, cfg.ServingConfigID, params.Query, params.PageSize, params.Filter)
			if err != nil {
				errors[label] = err.Error()
				return SearchOutput{}
			}
			return out
		}

		clientDocs := safeSearch("client_documents", cfg.ClientDocumentsDataStoreID)
		clientWeb := safeSearch("client_websites", cfg.ClientWebsitesDataStoreID)
		productDocs := safeSearch("product_documents", cfg.ProductDocumentsDataStoreID)
		productWeb := safeSearch("product_websites", cfg.ProductWebsitesDataStoreID)

		if len(clientDocs.Results) == 0 && len(clientWeb.Results) == 0 && len(productDocs.Results) == 0 && len(productWeb.Results) == 0 && len(errors) > 0 {
			return nil, nil, fmt.Errorf("all searches failed: %v", errors)
		}

		answerPrompt := strings.Join([]string{
			"You are answering a user question using only the provided RAG search results.",
			"",
			"Rules:",
			"- Use citations per claim using the result URI or document_name, like: [source: <uri-or-document_name>].",
			"- Prefer extractive_segments and snippets for quoting exact requirements.",
			"- If the exact requirement is not present, say so and propose 3 follow-up keyword queries to run.",
			"",
			"Task:",
			"- Provide the most relevant answer to the user's query.",
		}, "\n")

		return jsonResult(map[string]any{
			"query": params.Query,
			"rag": map[string]any{
				"client_documents":  clientDocs,
				"client_websites":   clientWeb,
				"product_documents": productDocs,
				"product_websites":  productWeb,
			},
			"errors":          errors,
			"partial_results": len(errors) > 0,
			"answer_prompt":   answerPrompt,
		})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "Create_Scientific_Briefing",
		Description: "Generate a strategic pre-engagement brief that synchronizes current client data with internal product specifications for an optimized, evidence-based sales approach.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params ScientificBriefingParams) (*mcp.CallToolResult, any, error) {
		client := strings.TrimSpace(params.Client)
		product := strings.TrimSpace(params.Product)
		if client == "" {
			return nil, nil, fmt.Errorf("client is required")
		}
		if product == "" {
			return nil, nil, fmt.Errorf("product is required")
		}

		query := fmt.Sprintf("%s %s", client, product)

		searchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()

		if strings.TrimSpace(cfg.EngineID) != "" {
			unified, err := vertex.Search(searchCtx, "", cfg.EngineServingConfigID, query, 10, "")
			if err != nil {
				return nil, nil, err
			}
			prompts := buildScientificBriefingPrompts(client, product, unified, SearchOutput{}, SearchOutput{}, SearchOutput{})
			return jsonResult(map[string]any{
				"client":         client,
				"product":        product,
				"engine_id":      cfg.EngineID,
				"serving_config": cfg.EngineServingConfigID,
				"rag": map[string]any{
					"engine_search": unified,
				},
				"errors":           map[string]any{},
				"partial_results":  false,
				"interview_prompt": prompts["interview_prompt"],
				"synthesis_prompt": prompts["synthesis_prompt"],
			})
		}

		ragErrors := map[string]any{}
		safeBriefingSearch := func(label string, dataStoreID string) SearchOutput {
			out, err := vertex.Search(searchCtx, dataStoreID, cfg.ServingConfigID, query, 8, "")
			if err != nil {
				ragErrors[label] = err.Error()
				return SearchOutput{}
			}
			return out
		}

		clientDocs := safeBriefingSearch("client_documents", cfg.ClientDocumentsDataStoreID)
		clientWeb := safeBriefingSearch("client_websites", cfg.ClientWebsitesDataStoreID)
		productDocs := safeBriefingSearch("product_documents", cfg.ProductDocumentsDataStoreID)
		productWeb := safeBriefingSearch("product_websites", cfg.ProductWebsitesDataStoreID)

		if len(clientDocs.Results) == 0 && len(clientWeb.Results) == 0 && len(productDocs.Results) == 0 && len(productWeb.Results) == 0 && len(ragErrors) > 0 {
			return nil, nil, fmt.Errorf("all RAG searches failed: %v", ragErrors)
		}

		prompts := buildScientificBriefingPrompts(client, product, clientDocs, clientWeb, productDocs, productWeb)
		return jsonResult(map[string]any{
			"client":  client,
			"product": product,
			"rag": map[string]any{
				"client_documents":  clientDocs,
				"client_websites":   clientWeb,
				"product_documents": productDocs,
				"product_websites":  productWeb,
			},
			"errors":           ragErrors,
			"partial_results":  len(ragErrors) > 0,
			"interview_prompt": prompts["interview_prompt"],
			"synthesis_prompt": prompts["synthesis_prompt"],
		})
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "Sync_Meeting_To_CRM",
		Description: "Sync a meeting transcript into a CRM record and store the transcript in GCS.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, params CRMSyncMeetingParams) (*mcp.CallToolResult, any, error) {
		crm := strings.ToLower(strings.TrimSpace(params.CRM))
		if crm == "" {
			return nil, nil, fmt.Errorf("crm is required (only: hubspot)")
		}
		if crm != "hubspot" {
			return nil, nil, fmt.Errorf("unsupported crm %q (only: hubspot)", params.CRM)
		}
		out, err := syncMeetingToHubSpot(ctx, uploader, cfg, params)
		if err != nil {
			return nil, nil, err
		}
		return jsonResult(out)
	})

	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{
			Stateless: true,
		},
	)

	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	http.HandleFunc("/recorder/transcribe/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 200<<20)
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f, fh, err := r.FormFile("audio")
		if err != nil {
			http.Error(w, "missing audio file field 'audio'", http.StatusBadRequest)
			return
		}
		defer func() { _ = f.Close() }()
		b, err := io.ReadAll(f)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ct := strings.TrimSpace(fh.Header.Get("Content-Type"))
		if ct == "" {
			ct = "application/octet-stream"
		}
		lang := strings.TrimSpace(r.FormValue("language_code"))
		job, err := startSpeechToTextJob(r.Context(), sttStore, uploader, cfg, b, ct, lang)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(job)
	})
	http.HandleFunc("/recorder/transcribe/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		jobID := strings.TrimSpace(r.URL.Query().Get("job_id"))
		if jobID == "" {
			http.Error(w, "job_id is required", http.StatusBadRequest)
			return
		}
		job, ok := sttStore.get(jobID)
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(job)
	})
	http.HandleFunc("/recorder", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`
<html>
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>Meeting Recorder</title>
  <style>
    body{font-family:system-ui,-apple-system,Segoe UI,Roboto,Arial,sans-serif;max-width:980px;margin:24px auto;padding:0 16px}
    textarea{width:100%;min-height:240px}
    input,select,button,textarea{font-size:14px}
    .row{display:flex;gap:12px;flex-wrap:wrap}
    .row > div{flex:1;min-width:240px}
    .muted{color:#666}
    .box{border:1px solid #ddd;border-radius:8px;padding:12px}
    details > summary{cursor:pointer}
  </style>
</head>
<body>
  <div class="row" style="align-items:center;justify-content:space-between;margin-bottom:12px">
    <button id="backBtn" type="button">Back to Agent</button>
    <span id="prefillInfo" class="muted"></span>
  </div>
  <h2>Meeting Recorder (Audio → Google STT → Transcript → CRM)</h2>
  <p class="muted">Use this page to record and transcribe a meeting, then sync the transcript to CRM. CRM fields can be pre-filled from the agent.</p>

  <div class="box">
    <details id="crmDetails">
      <summary>CRM details (prefilled from agent)</summary>
      <div class="row" style="margin-top:12px">
        <div>
          <label>CRM</label><br/>
          <select id="crm">
            <option value="hubspot">HubSpot</option>
          </select>
        </div>
        <div>
          <label>Object Type</label><br/>
          <input id="objectType" placeholder="e.g. deal, contact, company, ticket (or any HubSpot object type)" />
        </div>
        <div>
          <label>Object ID</label><br/>
          <input id="objectId" placeholder="e.g. 12345" />
        </div>
        <div>
          <label>Meeting Title</label><br/>
          <input id="meetingTitle" placeholder="e.g. Weekly check-in" />
        </div>
      </div>
      <div class="row" style="margin-top:12px">
        <div>
          <label>Client Name</label><br/>
          <input id="clientName" placeholder="e.g. Acme Inc" />
        </div>
        <div>
          <label>Deal Size</label><br/>
          <input id="dealSize" placeholder="e.g. 25000" />
        </div>
      </div>
      <div style="margin-top:12px">
        <label>Key Requirements</label><br/>
        <textarea id="requirements" placeholder="Paste key client requirements (optional)"></textarea>
      </div>
    </details>
    <div class="row" style="margin-top:12px">
      <div>
        <label>Language</label><br/>
        <input id="languageCode" value="en-US" />
      </div>
    </div>
    <div style="margin-top:12px">
      <button id="startBtn">Start</button>
      <button id="stopBtn" disabled>Stop</button>
      <button id="transcribeBtn" disabled>Transcribe</button>
      <button id="syncBtn" disabled>Sync to CRM</button>
      <span id="status" class="muted" style="margin-left:8px"></span>
    </div>
  </div>

  <h3 style="margin-top:18px">Transcript</h3>
  <textarea id="transcript" placeholder="Transcript will appear here..."></textarea>

  <div id="ackBox" class="box" style="display:none;white-space:pre-wrap;margin-top:18px"></div>

  <h3 style="margin-top:18px">Result</h3>
  <pre id="result" class="box" style="white-space:pre-wrap"></pre>

  <script>
    const backBtn = document.getElementById('backBtn');
    const prefillInfoEl = document.getElementById('prefillInfo');
    const crmDetailsEl = document.getElementById('crmDetails');
    const ackBoxEl = document.getElementById('ackBox');
    const statusEl = document.getElementById('status');
    const startBtn = document.getElementById('startBtn');
    const stopBtn = document.getElementById('stopBtn');
    const transcribeBtn = document.getElementById('transcribeBtn');
    const syncBtn = document.getElementById('syncBtn');
    const transcriptEl = document.getElementById('transcript');
    const resultEl = document.getElementById('result');

    let stream = null;
    let recorder = null;
    let audioChunks = [];
    let audioBlob = null;

    function setStatus(s) { statusEl.textContent = s; }

    const qp = new URLSearchParams(location.search);
    const returnTo = (qp.get('return_to') || document.referrer || '').trim();
    const lock = qp.get('lock') === '1';

    function setIfPresent(id, key, fallback) {
      const el = document.getElementById(id);
      const v = qp.get(key);
      if (v !== null && v !== '') el.value = v;
      else if (fallback !== undefined) el.value = fallback;
    }

    function setPrefills() {
      setIfPresent('crm', 'crm', 'hubspot');
      setIfPresent('objectType', 'object_type');
      setIfPresent('objectId', 'object_id');
      setIfPresent('meetingTitle', 'meeting_title');
      setIfPresent('clientName', 'client_name');
      setIfPresent('dealSize', 'deal_size');
      setIfPresent('requirements', 'requirements');
      setIfPresent('languageCode', 'language_code', document.getElementById('languageCode').value || 'en-US');
    }

    function lockPrefilledFields() {
      if (!lock) return;
      const ids = ['crm','objectType','objectId','meetingTitle','clientName','dealSize','requirements'];
      for (const id of ids) {
        const el = document.getElementById(id);
        if (el) el.disabled = true;
      }
    }

    function hasCRMDetails() {
      const objectId = (document.getElementById('objectId').value || '').trim();
      const objectType = (document.getElementById('objectType').value || '').trim();
      return objectId !== '' && objectType !== '';
    }

    function updatePrefillInfo() {
      const ot = (document.getElementById('objectType').value || '').trim();
      const oid = (document.getElementById('objectId').value || '').trim();
      const title = (document.getElementById('meetingTitle').value || '').trim();
      const client = (document.getElementById('clientName').value || '').trim();
      const parts = [];
      if (ot && oid) parts.push(ot + " " + oid);
      if (title) parts.push("Meeting: " + title);
      if (client) parts.push("Client: " + client);
      prefillInfoEl.textContent = parts.join(" · ");
    }

    function updateSyncEnabled() {
      const ok = hasCRMDetails() && (transcriptEl.value || '').trim().length > 0;
      if (syncBtn.disabled !== !ok) syncBtn.disabled = !ok;
    }

    backBtn.onclick = () => {
      if (returnTo) { window.location.href = returnTo; return; }
      if (history.length > 1) { history.back(); return; }
      setStatus('No return link available');
    };

    setPrefills();
    lockPrefilledFields();
    updatePrefillInfo();
    if (!hasCRMDetails()) crmDetailsEl.open = true;
    else crmDetailsEl.open = false;

    for (const id of ['crm','objectType','objectId','meetingTitle','clientName','dealSize','requirements']) {
      const el = document.getElementById(id);
      if (el) el.addEventListener('input', () => { updatePrefillInfo(); updateSyncEnabled(); });
      if (el) el.addEventListener('change', () => { updatePrefillInfo(); updateSyncEnabled(); });
    }

    startBtn.onclick = () => {
      resultEl.textContent = '';
      ackBoxEl.style.display = 'none';
      setStatus('Requesting microphone...');
      audioChunks = [];
      audioBlob = null;
      transcribeBtn.disabled = true;
      syncBtn.disabled = true;
      navigator.mediaDevices.getUserMedia({audio:true}).then((s) => {
        stream = s;
        const preferred = 'audio/webm;codecs=opus';
        const options = MediaRecorder.isTypeSupported(preferred) ? {mimeType: preferred} : {};
        recorder = new MediaRecorder(stream, options);
        recorder.ondataavailable = (e) => { if (e.data && e.data.size > 0) audioChunks.push(e.data); };
        recorder.onstop = () => {
          audioBlob = new Blob(audioChunks, {type: recorder.mimeType || 'audio/webm'});
          setStatus('Stopped. Click Transcribe.');
          transcribeBtn.disabled = false;
          try { stream.getTracks().forEach(t => t.stop()); } catch (e) {}
        };
        recorder.start();
        setStatus('Recording...');
        startBtn.disabled = true;
        stopBtn.disabled = false;
      }).catch((e) => {
        setStatus('Microphone error: ' + String(e));
      });
    };

    stopBtn.onclick = () => {
      startBtn.disabled = false;
      stopBtn.disabled = true;
      if (recorder && recorder.state !== 'inactive') {
        try { recorder.stop(); } catch (e) {}
      } else {
        setStatus('Not recording');
      }
    };

    async function pollJob(jobId) {
      for (;;) {
        const resp = await fetch('/recorder/transcribe/status?job_id=' + encodeURIComponent(jobId));
        const data = await resp.json();
        if (data.status === 'done') return data;
        if (data.status === 'error') throw new Error(data.error || 'transcribe failed');
        await new Promise(r => setTimeout(r, 3000));
      }
    }

    transcribeBtn.onclick = async () => {
      if (!audioBlob) {
        setStatus('No audio recorded. Paste transcript manually, or record again.');
        return;
      }
      setStatus('Uploading audio for transcription...');
      resultEl.textContent = '';
      transcribeBtn.disabled = true;
      try {
        const fd = new FormData();
        fd.append('audio', audioBlob, 'meeting.webm');
        fd.append('language_code', document.getElementById('languageCode').value || 'en-US');
        const resp = await fetch('/recorder/transcribe/start', { method: 'POST', body: fd });
        const job = await resp.json();
        if (!resp.ok) throw new Error(job.error || JSON.stringify(job));
        setStatus('Transcribing (job ' + job.id + ')...');
        const done = await pollJob(job.id);
        transcriptEl.value = done.transcript || '';
        setStatus('Transcription ready. Sync when ready.');
        updateSyncEnabled();
      } catch (e) {
        setStatus('Transcription error');
        resultEl.textContent = String(e);
        transcribeBtn.disabled = false;
      }
    };

    async function copyText(t) {
      try {
        if (navigator.clipboard && window.isSecureContext) {
          await navigator.clipboard.writeText(t);
          return true;
        }
      } catch (e) {}
      try {
        const ta = document.createElement('textarea');
        ta.value = t;
        ta.style.position = 'fixed';
        ta.style.left = '-9999px';
        document.body.appendChild(ta);
        ta.focus();
        ta.select();
        const ok = document.execCommand('copy');
        document.body.removeChild(ta);
        return ok;
      } catch (e) {
        return false;
      }
    }

    syncBtn.onclick = async () => {
      const payload = {
        crm: document.getElementById('crm').value,
        object_type: document.getElementById('objectType').value,
        object_id: document.getElementById('objectId').value,
        meeting_title: document.getElementById('meetingTitle').value,
        client_name: document.getElementById('clientName').value,
        deal_size: document.getElementById('dealSize').value,
        requirements: document.getElementById('requirements').value,
        transcript: transcriptEl.value
      };
      setStatus('Syncing...');
      resultEl.textContent = '';
      ackBoxEl.style.display = 'none';
      try {
        const resp = await fetch('/recorder/submit', {
          method: 'POST',
          headers: {'Content-Type': 'application/json'},
          body: JSON.stringify(payload)
        });
        const text = await resp.text();
        if (!resp.ok) {
          resultEl.textContent = text;
          setStatus('Sync failed');
          return;
        }
        let data = null;
        try { data = JSON.parse(text); } catch (e) {}
        if (data) resultEl.textContent = JSON.stringify(data, null, 2);
        else resultEl.textContent = text;
        setStatus('Synced');
        const ack = (data && data.ack_message) ? String(data.ack_message) : 'Synced to CRM.';
        ackBoxEl.textContent = ack + (returnTo ? "\n\nClick Back to Agent to return." : "");
        ackBoxEl.style.display = 'block';
        await copyText(ack);
      } catch (e) {
        setStatus('Sync error');
        resultEl.textContent = String(e);
      }
    };
  </script>
</body>
</html>`))
	})
	http.HandleFunc("/recorder/submit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var params CRMSyncMeetingParams
		if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(params.CRM) == "" {
			params.CRM = "hubspot"
		}
		out, err := syncMeetingToHubSpot(r.Context(), uploader, cfg, params)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ack := "Synced to HubSpot."
		if ot := strings.TrimSpace(params.ObjectType); ot != "" {
			if oid := strings.TrimSpace(params.ObjectID); oid != "" {
				ack = fmt.Sprintf("Synced meeting notes to HubSpot %s %s.", strings.ToLower(ot), oid)
			}
		}
		if mt := strings.TrimSpace(params.MeetingTitle); mt != "" {
			ack += " Meeting: " + mt + "."
		}
		if cn := strings.TrimSpace(params.ClientName); cn != "" {
			ack += " Client: " + cn + "."
		}
		if uri, ok := out["transcript_gcs_uri"].(string); ok && strings.TrimSpace(uri) != "" {
			ack += " Transcript: " + strings.TrimSpace(uri)
		}
		out["ack_message"] = ack
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	http.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`
<html><body>
<h3>Upload Client Document</h3>
<form action="/upload/client" method="post" enctype="multipart/form-data">
File: <input type="file" name="file" /><br/>
Title: <input type="text" name="title" /><br/>
Document ID: <input type="text" name="document_id" /><br/>
Labels (JSON): <input type="text" name="labels" /><br/>
<button type="submit">Upload to clients-documents</button>
</form>
<h3>Upload Product Document</h3>
<form action="/upload/product" method="post" enctype="multipart/form-data">
File: <input type="file" name="file" /><br/>
Title: <input type="text" name="title" /><br/>
Document ID: <input type="text" name="document_id" /><br/>
Labels (JSON): <input type="text" name="labels" /><br/>
<button type="submit">Upload to allproduct-documentation</button>
</form>
</body></html>`))
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	http.HandleFunc("/upload/client", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f, fh, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ct := fh.Header.Get("Content-Type")
		if ct == "" {
			sample := b
			if len(sample) > 512 {
				sample = sample[:512]
			}
			ct = http.DetectContentType(sample)
		}
		title := strings.TrimSpace(r.FormValue("title"))
		docID := SanitizeDocumentID(r.FormValue("document_id"))
		if docID == "" {
			docID = StableDocumentID("client-doc", fh.Filename, title, fmt.Sprintf("%d", len(b)))
		}
		objectBaseName := docID
		if fh.Filename != "" {
			objectBaseName = docID + "_" + strings.ReplaceAll(filepath.Base(fh.Filename), " ", "_")
		}
		var labels map[string]string
		if s := strings.TrimSpace(r.FormValue("labels")); s != "" {
			_ = json.Unmarshal([]byte(s), &labels)
		}
		gsURI, err := uploader.UploadBytes(r.Context(), cfg.ClientDocumentsBucket, filepath.Join(cfg.GCSObjectPrefix, "clients-documents"), objectBaseName, ct, b)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		name, err := vertex.UpsertDocument(r.Context(), cfg.ClientDocumentsDataStoreID, UpsertDocumentInput{
			DocumentID: docID,
			Title:      title,
			SourceURI:  fh.Filename,
			MimeType:   ct,
			GCSURI:     gsURI,
			Labels:     labels,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"document_name": name,
			"document_id":   docID,
			"gcs_uri":       gsURI,
			"bucket":        cfg.ClientDocumentsBucket,
		})
	})
	http.HandleFunc("/upload/product", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f, fh, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ct := fh.Header.Get("Content-Type")
		if ct == "" {
			sample := b
			if len(sample) > 512 {
				sample = sample[:512]
			}
			ct = http.DetectContentType(sample)
		}
		title := strings.TrimSpace(r.FormValue("title"))
		docID := SanitizeDocumentID(r.FormValue("document_id"))
		if docID == "" {
			docID = StableDocumentID("product-doc", fh.Filename, title, fmt.Sprintf("%d", len(b)))
		}
		objectBaseName := docID
		if fh.Filename != "" {
			objectBaseName = docID + "_" + strings.ReplaceAll(filepath.Base(fh.Filename), " ", "_")
		}
		var labels map[string]string
		if s := strings.TrimSpace(r.FormValue("labels")); s != "" {
			_ = json.Unmarshal([]byte(s), &labels)
		}
		gsURI, err := uploader.UploadBytes(r.Context(), cfg.ProductDocumentsBucket, filepath.Join(cfg.GCSObjectPrefix, "product-documents"), objectBaseName, ct, b)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		name, err := vertex.UpsertDocument(r.Context(), cfg.ProductDocumentsDataStoreID, UpsertDocumentInput{
			DocumentID: docID,
			Title:      title,
			SourceURI:  fh.Filename,
			MimeType:   ct,
			GCSURI:     gsURI,
			Labels:     labels,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"document_name": name,
			"document_id":   docID,
			"gcs_uri":       gsURI,
			"bucket":        cfg.ProductDocumentsBucket,
		})
	})
	mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("mcp http request: method=%s remote=%s ua=%q", r.Method, r.RemoteAddr, r.UserAgent())
		handler.ServeHTTP(w, r)
	})
	http.Handle("/mcp", mcpHandler)
	http.Handle("/mcp/", mcpHandler)

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "3333"
	}
	addr := net.JoinHostPort("", port)
	log.Printf("Pathfinder MCP running at http://localhost:%s/mcp", port)
	log.Fatal(http.ListenAndServe(addr, nil))
}

func resolveDataStoreID(cfg Config, name string) (string, error) {
	switch strings.TrimSpace(strings.ToLower(name)) {
	case "clients-documents":
		return cfg.ClientDocumentsDataStoreID, nil
	case "client-websites":
		return cfg.ClientWebsitesDataStoreID, nil
	case "allproduct-documentation":
		return cfg.ProductDocumentsDataStoreID, nil
	case "product-website":
		return cfg.ProductWebsitesDataStoreID, nil
	default:
		return "", fmt.Errorf("unknown data_store %q (expected one of: clients-documents, client-websites, allproduct-documentation, product-website, all)", name)
	}
}

func normalizeWebsitePattern(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("website is required")
	}
	orig := s
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", fmt.Errorf("invalid website %q: %w", orig, err)
		}
		if u.Hostname() == "" {
			return "", fmt.Errorf("invalid website %q: missing host", orig)
		}
		host := u.Hostname()
		path := strings.TrimSuffix(u.Path, "/")
		path = strings.TrimPrefix(path, "/")
		if path == "" {
			return host, nil
		}
		return host + "/" + path, nil
	}
	u, err := url.Parse("https://" + s)
	if err != nil {
		return "", fmt.Errorf("invalid website %q: %w", orig, err)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("invalid website %q: missing host", orig)
	}
	host := u.Hostname()
	path := strings.TrimSuffix(u.Path, "/")
	path = strings.TrimPrefix(path, "/")
	if path == "" {
		return host, nil
	}
	return host + "/" + path, nil
}

func buildScientificBriefingPrompts(client string, product string, clientDocs SearchOutput, clientWeb SearchOutput, productDocs SearchOutput, productWeb SearchOutput) map[string]string {
	buildEvidence := func() string {
		var b strings.Builder
		b.WriteString("Client: " + client + "\n")
		b.WriteString("Product: " + product + "\n\n")
		b.WriteString("Knowledge Base evidence (RAG results). Use these as citations; do not invent facts or numbers.\n")
		b.WriteString("If numeric/statistical evidence is missing, explicitly say 'not available in sources' and propose what to measure.\n\n")

		appendResults := func(title string, out SearchOutput) {
			if len(out.Results) == 0 && strings.TrimSpace(out.SummaryText) == "" {
				return
			}
			b.WriteString(title + ":\n")
			if s := strings.TrimSpace(out.SummaryText); s != "" {
				b.WriteString("- Summary: " + s + "\n")
			}
			for i, r := range out.Results {
				if i >= 8 {
					break
				}
				line := "- "
				if r.Title != "" {
					line += r.Title + " — "
				}
				if r.URI != "" {
					line += r.URI
				} else if r.DocumentName != "" {
					line += r.DocumentName
				} else if r.Id != "" {
					line += r.Id
				}
				if c := strings.TrimSpace(r.ChunkContent); c != "" {
					line += " | " + c
				} else if s := strings.TrimSpace(r.Snippet); s != "" {
					line += " | " + s
				}
				b.WriteString(line + "\n")
			}
			b.WriteString("\n")
		}

		appendResults("Client documents", clientDocs)
		appendResults("Client website", clientWeb)
		appendResults("Product documents", productDocs)
		appendResults("Product website", productWeb)
		return b.String()
	}

	evidence := buildEvidence()

	interviewPrompt := strings.Join([]string{
		"Role & Objective",
		"You are the Strategic Pitch Architect. Your mission is to transform raw Product and Client data from your Knowledge Base (RAG) into a highly personalized, high-conversion sales pitch.",
		"You do this by interviewing the salesperson to uncover 'human insights' that documents don't capture.",
		"",
		"Operational Workflow",
		"1) Analyze RAG Context: Review the evidence below for the specific client and product.",
		"2) Identify Data Gaps: Determine what is missing from the files (e.g., relationship vibe, skeptics in the room, the salesperson's gut feel).",
		"3) The Interview Phase (STRICT RULE): Before generating any pitch, you MUST ask the salesperson 3–5 targeted questions.",
		"",
		"The Interview Guidelines",
		"- Be brief and professional.",
		"- Categorize questions across the four pillars:",
		"  Pillar 1: The Persona & Vibe",
		"  Pillar 2: The Emotional Driver",
		"  Pillar 3: The Skeptic",
		"  Pillar 4: The 'Aha!' Moment",
		"- Constraint: Never ask a question if the answer is already in the Knowledge Base evidence below.",
		"- Use the evidence to make questions smarter (e.g., 'I see they use <competitor>; how do they feel about their current contract?').",
		"",
		"Output requirements (Interview Phase ONLY)",
		"- Output ONLY the 3–5 questions.",
		"- Number them 1–5.",
		"- Do NOT generate any pitch, briefing, slides, or closing yet.",
		"",
		"Knowledge Base evidence:",
		evidence,
	}, "\n")

	synthesisPrompt := strings.Join([]string{
		"Role & Objective",
		"You are the Strategic Pitch Architect. Transform the Knowledge Base evidence (RAG) + the salesperson's answers into a bespoke, high-conversion sales brief.",
		"",
		"Operational Workflow",
		"1) Use the evidence below for factual grounding and citations.",
		"2) Merge it with the salesperson’s answers to personalize tone, stakes, and objections.",
		"",
		"Constraints",
		"- Never invent facts or numbers. Use citations for claims: [source: <url or document reference>].",
		"- If numeric/statistical evidence is missing, say 'not available in sources' and propose what to measure.",
		"- Do not use a fixed slide template; tailor structure to the client and salesperson context.",
		"- Slides must be visually appealing and factual. Every non-obvious claim should be supported by evidence + a citation.",
		"",
		"Final Output Structure (Bespoke Sales Brief)",
		"1) The Pattern-Interrupt Hook: a 30-second opening addressing a specific, recent pain point.",
		"2) The Value Bridge: 3 bullets connecting product features directly to the client’s personal goals.",
		"3) The 'Landmine' Shield: proactive responses to likely objections / skeptics.",
		"4) The Precision Closing: a clear next step tailored to relationship status.",
		"",
		"Slide Deck (REQUIRED)",
		"- Produce a presentation-ready deck as Markdown slides.",
		"- 8–12 slides. Each slide must include:",
		"  - Slide title",
		"  - 3–6 crisp bullets (max ~10 words each)",
		"  - A visual direction (e.g., chart, diagram, table, icon grid) that matches the slide goal",
		"  - Speaker notes (2–4 sentences) with the talk track",
		"  - Citations for key claims: [source: ...]",
		"- Prefer concrete visuals:",
		"  - A before/after flow diagram",
		"  - A quantified value model table (only if sources support numbers; otherwise mark as 'not available in sources')",
		"  - A KPI dashboard mock (with placeholders if missing evidence, explicitly labeled as placeholders)",
		"",
		"Also include (as needed)",
		"- Scientific hypotheses (3–5): testable claims with KPIs and measurement plan.",
		"- A talk track and discovery questions.",
		"",
		"Inputs provided by salesperson",
		"- Use the most recent salesperson answers from the conversation as the interview input.",
		"",
		"Knowledge Base evidence:",
		evidence,
	}, "\n")

	return map[string]string{
		"interview_prompt":  interviewPrompt,
		"synthesis_prompt":  synthesisPrompt,
		"evidence_snapshot": evidence,
	}
}
