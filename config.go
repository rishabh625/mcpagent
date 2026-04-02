package main

import (
	"fmt"
	"os"
)

type Config struct {
	ProjectID             string
	Location              string
	EngineID              string
	EngineServingConfigID string

	ClientDocumentsDataStoreID  string
	ClientWebsitesDataStoreID   string
	ProductDocumentsDataStoreID string
	ProductWebsitesDataStoreID  string

	ClientDocumentsBucket  string
	ProductDocumentsBucket string

	Branch          string
	ServingConfigID string
	GCSObjectPrefix string

	MaxInlineBytes int
}

func LoadConfig() (Config, error) {
	cfg := Config{
		ProjectID:             os.Getenv("PROJECT_ID"),
		Location:              os.Getenv("LOCATION"),
		EngineID:              os.Getenv("ENGINE_ID"),
		EngineServingConfigID: os.Getenv("ENGINE_SERVING_CONFIG_ID"),

		ClientDocumentsDataStoreID:  os.Getenv("CLIENT_DOCUMENTS_DATA_STORE_ID"),
		ClientWebsitesDataStoreID:   os.Getenv("CLIENT_WEBSITES_DATA_STORE_ID"),
		ProductDocumentsDataStoreID: os.Getenv("PRODUCT_DOCUMENTS_DATA_STORE_ID"),
		ProductWebsitesDataStoreID:  os.Getenv("PRODUCT_WEBSITES_DATA_STORE_ID"),

		ClientDocumentsBucket:  os.Getenv("CLIENT_DOCUMENTS_BUCKET"),
		ProductDocumentsBucket: os.Getenv("PRODUCT_DOCUMENTS_BUCKET"),

		Branch:          os.Getenv("BRANCH"),
		ServingConfigID: os.Getenv("SERVING_CONFIG_ID"),
		GCSObjectPrefix: os.Getenv("GCS_OBJECT_PREFIX"),

		MaxInlineBytes: 1_000_000,
	}
	if cfg.Location == "" {
		cfg.Location = "global"
	}
	if cfg.Branch == "" {
		cfg.Branch = "default_branch"
	}
	if cfg.ServingConfigID == "" {
		cfg.ServingConfigID = "default_config"
	}
	if cfg.EngineServingConfigID == "" {
		cfg.EngineServingConfigID = "default_search"
	}
	if cfg.GCSObjectPrefix == "" {
		cfg.GCSObjectPrefix = "uploads"
	}
	if cfg.ClientDocumentsBucket == "" {
		cfg.ClientDocumentsBucket = "clients-pathfinder-ai"
	}
	if cfg.ProductDocumentsBucket == "" {
		cfg.ProductDocumentsBucket = "products-pathfinder-ai"
	}

	if cfg.ProjectID == "" {
		return Config{}, fmt.Errorf("missing env var PROJECT_ID")
	}
	if cfg.ClientDocumentsDataStoreID == "" {
		return Config{}, fmt.Errorf("missing env var CLIENT_DOCUMENTS_DATA_STORE_ID")
	}
	if cfg.ClientWebsitesDataStoreID == "" {
		return Config{}, fmt.Errorf("missing env var CLIENT_WEBSITES_DATA_STORE_ID")
	}
	if cfg.ProductDocumentsDataStoreID == "" {
		return Config{}, fmt.Errorf("missing env var PRODUCT_DOCUMENTS_DATA_STORE_ID")
	}
	if cfg.ProductWebsitesDataStoreID == "" {
		return Config{}, fmt.Errorf("missing env var PRODUCT_WEBSITES_DATA_STORE_ID")
	}
	return cfg, nil
}
