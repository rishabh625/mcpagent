package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	discoveryengine "cloud.google.com/go/discoveryengine/apiv1"
	"cloud.google.com/go/discoveryengine/apiv1/discoveryenginepb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/structpb"
)

type VertexAISearch struct {
	projectID             string
	location              string
	branch                string
	engineID              string
	engineServingConfigID string

	docClient    *discoveryengine.DocumentClient
	searchClient *discoveryengine.SearchClient
	siteClient   *discoveryengine.SiteSearchEngineClient
}

func NewVertexAISearch(ctx context.Context, cfg Config) (*VertexAISearch, error) {
	endpoint := fmt.Sprintf("%s-discoveryengine.googleapis.com:443", cfg.Location)
	opts := []option.ClientOption{option.WithEndpoint(endpoint)}

	docClient, err := discoveryengine.NewDocumentClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("create discovery engine document client: %w", err)
	}
	searchClient, err := discoveryengine.NewSearchClient(ctx, opts...)
	if err != nil {
		_ = docClient.Close()
		return nil, fmt.Errorf("create discovery engine search client: %w", err)
	}
	siteClient, err := discoveryengine.NewSiteSearchEngineClient(ctx, opts...)
	if err != nil {
		_ = searchClient.Close()
		_ = docClient.Close()
		return nil, fmt.Errorf("create discovery engine site search client: %w", err)
	}
	return &VertexAISearch{
		projectID:             cfg.ProjectID,
		location:              cfg.Location,
		branch:                cfg.Branch,
		engineID:              strings.TrimSpace(cfg.EngineID),
		engineServingConfigID: strings.TrimSpace(cfg.EngineServingConfigID),
		docClient:             docClient,
		searchClient:          searchClient,
		siteClient:            siteClient,
	}, nil
}

func (v *VertexAISearch) Close() error {
	_ = v.siteClient.Close()
	_ = v.searchClient.Close()
	return v.docClient.Close()
}

func (v *VertexAISearch) BranchParent(dataStoreID string) string {
	return fmt.Sprintf("projects/%s/locations/%s/collections/default_collection/dataStores/%s/branches/%s", v.projectID, v.location, dataStoreID, v.branch)
}

func (v *VertexAISearch) ServingConfig(dataStoreID string, servingConfigID string) string {
	return fmt.Sprintf("projects/%s/locations/%s/collections/default_collection/dataStores/%s/servingConfigs/%s", v.projectID, v.location, dataStoreID, servingConfigID)
}

func (v *VertexAISearch) EngineParent(engineID string) string {
	return fmt.Sprintf("projects/%s/locations/%s/collections/default_collection/engines/%s", v.projectID, v.location, engineID)
}

func (v *VertexAISearch) EngineServingConfig(engineID string, servingConfigID string) string {
	return fmt.Sprintf("%s/servingConfigs/%s", v.EngineParent(engineID), servingConfigID)
}

func (v *VertexAISearch) SiteSearchEngineParent(dataStoreID string) string {
	return fmt.Sprintf("projects/%s/locations/%s/collections/default_collection/dataStores/%s/siteSearchEngine", v.projectID, v.location, dataStoreID)
}

type UpsertDocumentInput struct {
	DocumentID  string
	Title       string
	SourceURI   string
	MimeType    string
	InlineBytes []byte
	GCSURI      string
	Labels      map[string]string
}

func (v *VertexAISearch) UpsertDocument(ctx context.Context, dataStoreID string, in UpsertDocumentInput) (string, error) {
	if in.DocumentID == "" {
		return "", fmt.Errorf("document_id is required")
	}
	if in.MimeType == "" {
		in.MimeType = "text/plain"
	}

	doc := &discoveryenginepb.Document{
		SchemaId: "default_schema",
	}

	meta := map[string]any{}
	if in.Title != "" {
		meta["title"] = in.Title
	}
	if in.SourceURI != "" {
		meta["source_uri"] = in.SourceURI
	}
	if len(in.Labels) > 0 {
		labels := map[string]any{}
		for k, v := range in.Labels {
			labels[k] = v
		}
		meta["labels"] = labels
	}
	st, err := structpb.NewStruct(meta)
	if err != nil {
		return "", fmt.Errorf("build struct data: %w", err)
	}
	doc.Data = &discoveryenginepb.Document_StructData{StructData: st}

	switch {
	case in.GCSURI != "":
		doc.Content = &discoveryenginepb.Document_Content{
			MimeType: in.MimeType,
			Content:  &discoveryenginepb.Document_Content_Uri{Uri: in.GCSURI},
		}
	case len(in.InlineBytes) > 0:
		doc.Content = &discoveryenginepb.Document_Content{
			MimeType: in.MimeType,
			Content:  &discoveryenginepb.Document_Content_RawBytes{RawBytes: in.InlineBytes},
		}
	default:
		return "", fmt.Errorf("either inline bytes or gcs uri must be provided")
	}

	createReq := &discoveryenginepb.CreateDocumentRequest{
		Parent:     v.BranchParent(dataStoreID),
		DocumentId: in.DocumentID,
		Document:   doc,
	}
	created, err := v.docClient.CreateDocument(ctx, createReq)
	if err == nil {
		return created.GetName(), nil
	}
	if status.Code(err) != codes.AlreadyExists {
		return "", fmt.Errorf("create document: %w", err)
	}

	doc.Name = fmt.Sprintf("%s/documents/%s", v.BranchParent(dataStoreID), in.DocumentID)
	updateReq := &discoveryenginepb.UpdateDocumentRequest{
		Document: doc,
		UpdateMask: &fieldmaskpb.FieldMask{
			Paths: []string{"schema_id", "content", "struct_data"},
		},
	}
	updated, err := v.docClient.UpdateDocument(ctx, updateReq)
	if err != nil {
		return "", fmt.Errorf("update document: %w", err)
	}
	return updated.GetName(), nil
}

type SearchResult struct {
	DocumentName       string   `json:"document_name"`
	Id                 string   `json:"id,omitempty"`
	Title              string   `json:"title,omitempty"`
	URI                string   `json:"uri,omitempty"`
	Snippet            string   `json:"snippet,omitempty"`
	SnippetStatus      string   `json:"snippet_status,omitempty"`
	ExtractiveAnswers  []string `json:"extractive_answers,omitempty"`
	ExtractiveSegments []string `json:"extractive_segments,omitempty"`
	ChunkName          string   `json:"chunk_name,omitempty"`
	ChunkContent       string   `json:"chunk_content,omitempty"`
}

type SearchOutput struct {
	TotalSize         int64          `json:"total_size"`
	CorrectedQuery    string         `json:"corrected_query,omitempty"`
	SummaryText       string         `json:"summary_text,omitempty"`
	SummaryReasons    []string       `json:"summary_reasons,omitempty"`
	SummaryReferences []any          `json:"summary_references,omitempty"`
	Results           []SearchResult `json:"results"`
}

func (v *VertexAISearch) Search(ctx context.Context, dataStoreID string, servingConfigID string, query string, pageSize int32, filter string) (SearchOutput, error) {
	if pageSize <= 0 || pageSize > 50 {
		pageSize = 10
	}
	isEnterpriseDisabled := func(err error) bool {
		st, ok := status.FromError(err)
		if !ok {
			return false
		}
		if st.Code() != codes.FailedPrecondition {
			return false
		}
		return strings.Contains(strings.ToLower(st.Message()), "enterprise edition")
	}

	type contentMode int
	const (
		contentModeEnterprise contentMode = iota
		contentModeBasic
	)

	searchOnce := func(mode discoveryenginepb.SearchRequest_ContentSearchSpec_SearchResultMode, cm contentMode) (SearchOutput, error) {
		servingConfig := v.ServingConfig(dataStoreID, servingConfigID)
		session := ""
		if v.engineID != "" {
			engineServingConfigID := v.engineServingConfigID
			if engineServingConfigID == "" {
				engineServingConfigID = servingConfigID
			}
			servingConfig = v.EngineServingConfig(v.engineID, engineServingConfigID)
			session = fmt.Sprintf("%s/sessions/-", v.EngineParent(v.engineID))
		}

		var css *discoveryenginepb.SearchRequest_ContentSearchSpec
		switch cm {
		case contentModeEnterprise:
			css = &discoveryenginepb.SearchRequest_ContentSearchSpec{
				SearchResultMode: mode,
				ChunkSpec: &discoveryenginepb.SearchRequest_ContentSearchSpec_ChunkSpec{
					NumPreviousChunks: 1,
					NumNextChunks:     1,
				},
				SnippetSpec: &discoveryenginepb.SearchRequest_ContentSearchSpec_SnippetSpec{
					ReturnSnippet: true,
				},
				ExtractiveContentSpec: &discoveryenginepb.SearchRequest_ContentSearchSpec_ExtractiveContentSpec{
					MaxExtractiveAnswerCount:  3,
					MaxExtractiveSegmentCount: 3,
					NumPreviousSegments:       1,
					NumNextSegments:           1,
				},
				SummarySpec: &discoveryenginepb.SearchRequest_ContentSearchSpec_SummarySpec{
					SummaryResultCount:           5,
					IncludeCitations:             true,
					IgnoreAdversarialQuery:       true,
					IgnoreNonSummarySeekingQuery: false,
					UseSemanticChunks:            true,
				},
			}
		case contentModeBasic:
			css = &discoveryenginepb.SearchRequest_ContentSearchSpec{
				SearchResultMode: mode,
			}
		}

		req := &discoveryenginepb.SearchRequest{
			ServingConfig: servingConfig,
			Query:         query,
			PageSize:      pageSize,
			Filter:        filter,
			Session:       session,
			SpellCorrectionSpec: &discoveryenginepb.SearchRequest_SpellCorrectionSpec{
				Mode: discoveryenginepb.SearchRequest_SpellCorrectionSpec_AUTO,
			},
			ContentSearchSpec: css,
		}
		it := v.searchClient.Search(ctx, req)

		out := SearchOutput{
			Results: make([]SearchResult, 0, pageSize),
		}
		first := true
		for {
			r, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				if first {
					if st, ok := status.FromError(err); ok {
						if st.Code() == codes.InvalidArgument || st.Code() == codes.FailedPrecondition {
							return SearchOutput{}, err
						}
					}
				}
				return SearchOutput{}, fmt.Errorf("search: %w", err)
			}
			first = false

			doc := r.GetDocument()
			sr := SearchResult{
				DocumentName: doc.GetName(),
				Id:           doc.GetId(),
			}

			if c := r.GetChunk(); c != nil {
				sr.ChunkName = c.GetName()
				content := strings.TrimSpace(c.GetContent())
				if len(content) > 1200 {
					content = content[:1200] + "…"
				}
				sr.ChunkContent = content
				if dm := c.GetDocumentMetadata(); dm != nil {
					if sr.Title == "" {
						sr.Title = dm.GetTitle()
					}
					if sr.URI == "" {
						sr.URI = dm.GetUri()
					}
				}
				if ud := c.GetDerivedStructData(); ud != nil {
					if titleVal, ok := ud.Fields["title"]; ok {
						sr.Title = titleVal.GetStringValue()
					}
					if uriVal, ok := ud.Fields["uri"]; ok {
						sr.URI = uriVal.GetStringValue()
					}
				}
			}

			if ud := doc.GetDerivedStructData(); ud != nil {
				if sr.Title == "" {
					if titleVal, ok := ud.Fields["title"]; ok {
						sr.Title = titleVal.GetStringValue()
					}
				}
				if sr.URI == "" {
					if uriVal, ok := ud.Fields["uri"]; ok {
						sr.URI = uriVal.GetStringValue()
					}
				}
				if ssVal, ok := ud.Fields["snippet_status"]; ok {
					sr.SnippetStatus = ssVal.GetStringValue()
				}
				if snipVal, ok := ud.Fields["snippets"]; ok {
					for _, v := range snipVal.GetListValue().GetValues() {
						if s := strings.TrimSpace(v.GetStringValue()); s != "" {
							sr.Snippet = s
							break
						}
					}
				}
				if sr.Snippet == "" {
					if snipVal, ok := ud.Fields["snippet"]; ok {
						sr.Snippet = strings.TrimSpace(snipVal.GetStringValue())
					}
				}
				if eaVal, ok := ud.Fields["extractive_answers"]; ok {
					for _, v := range eaVal.GetListValue().GetValues() {
						if s := strings.TrimSpace(v.GetStringValue()); s != "" {
							sr.ExtractiveAnswers = append(sr.ExtractiveAnswers, s)
						}
					}
				}
				if esVal, ok := ud.Fields["extractive_segments"]; ok {
					for _, v := range esVal.GetListValue().GetValues() {
						if s := strings.TrimSpace(v.GetStringValue()); s != "" {
							sr.ExtractiveSegments = append(sr.ExtractiveSegments, s)
						}
					}
				}
			}
			out.Results = append(out.Results, sr)
		}
		if it.Response != nil {
			if resp, ok := it.Response.(*discoveryenginepb.SearchResponse); ok {
				out.TotalSize = int64(resp.GetTotalSize())
				out.CorrectedQuery = resp.GetCorrectedQuery()
				if s := resp.GetSummary(); s != nil {
					out.SummaryText = s.GetSummaryText()
					for _, r := range s.GetSummarySkippedReasons() {
						out.SummaryReasons = append(out.SummaryReasons, r.String())
					}
					if swm := s.GetSummaryWithMetadata(); swm != nil {
						for _, ref := range swm.GetReferences() {
							out.SummaryReferences = append(out.SummaryReferences, ref)
						}
					}
				}
			}
		}
		return out, nil
	}

	out, err := searchOnce(discoveryenginepb.SearchRequest_ContentSearchSpec_CHUNKS, contentModeEnterprise)
	if err == nil {
		return out, nil
	}
	if isEnterpriseDisabled(err) {
		out, err = searchOnce(discoveryenginepb.SearchRequest_ContentSearchSpec_DOCUMENTS, contentModeBasic)
		if err != nil {
			return SearchOutput{}, fmt.Errorf("search: %w", err)
		}
		return out, nil
	}
	if st, ok := status.FromError(err); ok {
		if st.Code() != codes.InvalidArgument && st.Code() != codes.FailedPrecondition {
			return SearchOutput{}, fmt.Errorf("search: %w", err)
		}
	}
	out, err = searchOnce(discoveryenginepb.SearchRequest_ContentSearchSpec_DOCUMENTS, contentModeEnterprise)
	if err != nil {
		return SearchOutput{}, fmt.Errorf("search: %w", err)
	}
	return out, nil
}

type EnsureTargetSiteOutput struct {
	TargetSiteName       string `json:"target_site_name"`
	ProvidedUriPattern   string `json:"provided_uri_pattern"`
	GeneratedUriPattern  string `json:"generated_uri_pattern,omitempty"`
	RootDomainUri        string `json:"root_domain_uri,omitempty"`
	SiteVerificationInfo any    `json:"site_verification_info,omitempty"`
	IndexingStatus       string `json:"indexing_status,omitempty"`
	FailureReason        any    `json:"failure_reason,omitempty"`
	ExactMatch           bool   `json:"exact_match,omitempty"`
}

func siteToEnsureTargetSiteOutput(site *discoveryenginepb.TargetSite) EnsureTargetSiteOutput {
	out := EnsureTargetSiteOutput{
		TargetSiteName:      site.GetName(),
		ProvidedUriPattern:  site.GetProvidedUriPattern(),
		GeneratedUriPattern: site.GetGeneratedUriPattern(),
		RootDomainUri:       site.GetRootDomainUri(),
		IndexingStatus:      site.GetIndexingStatus().String(),
		ExactMatch:          site.GetExactMatch(),
	}

	if svi := site.GetSiteVerificationInfo(); svi != nil {
		m := map[string]any{
			"site_verification_state": svi.GetSiteVerificationState().String(),
		}
		if t := svi.GetVerifyTime(); t != nil {
			m["verify_time"] = t.AsTime().UTC().Format(time.RFC3339)
		}
		out.SiteVerificationInfo = m
	}

	if fr := site.GetFailureReason(); fr != nil {
		switch x := fr.GetFailure().(type) {
		case *discoveryenginepb.TargetSite_FailureReason_QuotaFailure_:
			if x.QuotaFailure != nil {
				out.FailureReason = map[string]any{
					"quota_failure": map[string]any{
						"total_required_quota": x.QuotaFailure.GetTotalRequiredQuota(),
					},
				}
			}
		default:
			out.FailureReason = fr.String()
		}
	}

	return out
}

func (v *VertexAISearch) EnsureTargetSiteInclude(ctx context.Context, dataStoreID string, providedUriPattern string, exactMatch bool) (EnsureTargetSiteOutput, error) {
	providedUriPattern = strings.TrimSpace(providedUriPattern)
	if providedUriPattern == "" {
		return EnsureTargetSiteOutput{}, fmt.Errorf("provided_uri_pattern is required")
	}

	req := &discoveryenginepb.CreateTargetSiteRequest{
		Parent: v.SiteSearchEngineParent(dataStoreID),
		TargetSite: &discoveryenginepb.TargetSite{
			ProvidedUriPattern: providedUriPattern,
			Type:               discoveryenginepb.TargetSite_INCLUDE,
			ExactMatch:         exactMatch,
		},
	}
	op, err := v.siteClient.CreateTargetSite(ctx, req)
	if err == nil {
		site, err := op.Wait(ctx)
		if err != nil {
			return EnsureTargetSiteOutput{}, fmt.Errorf("create target site wait: %w", err)
		}
		return siteToEnsureTargetSiteOutput(site), nil
	}

	if status.Code(err) != codes.AlreadyExists {
		return EnsureTargetSiteOutput{}, fmt.Errorf("create target site: %w", err)
	}

	it := v.siteClient.ListTargetSites(ctx, &discoveryenginepb.ListTargetSitesRequest{
		Parent: v.SiteSearchEngineParent(dataStoreID),
	})
	for {
		site, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return EnsureTargetSiteOutput{}, fmt.Errorf("list target sites: %w", err)
		}
		if strings.EqualFold(strings.TrimSpace(site.GetProvidedUriPattern()), providedUriPattern) && site.GetType() == discoveryenginepb.TargetSite_INCLUDE {
			return siteToEnsureTargetSiteOutput(site), nil
		}
	}

	return EnsureTargetSiteOutput{
		TargetSiteName:     "",
		ProvidedUriPattern: providedUriPattern,
		ExactMatch:         exactMatch,
	}, nil
}
