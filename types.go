package main

import (
	"net/http"
	"time"
)

type PowerState string
type NetworkType string

type VMwareWorkstationClient struct {
	baseURL          string
	username         string
	password         string
	httpClient       *http.Client
	additionalConfig map[string]string

	// Operator plugin settings (PluginConfig.Settings), parsed in Init.
	operationTimeout time.Duration
	ipLookupTimeout  time.Duration
	ipPollInterval   time.Duration
}

// vmrest API Responses
type VMInfo struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type VMParam struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type VMPowerResponse struct {
	PowerState string `json:"power_state"`
}

type VMIPResponse struct {
	IP string `json:"ip"`
}

type VMErrorResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// vmrest API Requests
type CloneRequest struct {
	Name     string `json:"name"`
	ParentID string `json:"parentId"`
}

type ConfigRequest struct {
	Processors int `json:"processors"`
	Memory     int `json:"memory"`
}

type NICRequest struct {
	Type  NetworkType `json:"type"`
	Vmnet string      `json:"vmnet,omitempty"`
}

type RegisterVMRequest struct {
	Name string `json:"name"`
	Path string `json:"path"`
}
