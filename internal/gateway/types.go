// Package gateway is the Hatchyard gateway: client keys, grants, an audit log,
// an encrypted secret store, a registry of bundles and tools, the MCP endpoint
// and the operator API.
//
// The shared types live in the leaf package model so the store can use them
// without an import cycle; they are re-exported here so callers write
// gateway.Bundle, gateway.Tool and so on.
package gateway

import "github.com/hatch-work/hatchyard/internal/gateway/model"

type (
	Tool           = model.Tool
	HandlerContext = model.HandlerContext
	Bundle         = model.Bundle
	Key            = model.Key
	Status         = model.Status
	Call           = model.Call
	CallFilter     = model.CallFilter
	CallPage       = model.CallPage
	CallStats      = model.CallStats
	CallCounts     = model.CallCounts
	ToolCounts     = model.ToolCounts
	DayCounts      = model.DayCounts
	KeyCounts      = model.KeyCounts
	KeyDayCounts   = model.KeyDayCounts
	Executor       = model.Executor
	UpstreamError  = model.UpstreamError
	Scan           = model.Scan
	ScanSummary    = model.ScanSummary
	Finding        = model.Finding
	Vulnerability  = model.Vulnerability
)

const (
	StatusOK              = model.StatusOK
	StatusRefused         = model.StatusRefused
	StatusUnauthenticated = model.StatusUnauthenticated
	StatusRevoked         = model.StatusRevoked
	StatusRateLimited     = model.StatusRateLimited
	StatusUpstreamError   = model.StatusUpstreamError
	StatusUpstreamTimeout = model.StatusUpstreamTimeout
	StatusHandlerError    = model.StatusHandlerError
	StatusNotFound        = model.StatusNotFound
	StatusStarted         = model.StatusStarted

	ResultOK      = model.ResultOK
	ResultError   = model.ResultError
	ResultDenied  = model.ResultDenied
	ResultRunning = model.ResultRunning

	MaxCallDays     = model.MaxCallDays
	KeyKindMember   = model.KeyKindMember
	KeyKindOperator = model.KeyKindOperator
	KeyKindObserver = model.KeyKindObserver
	KeyKindAgent    = model.KeyKindAgent
	KeyKindTool     = model.KeyKindTool
	KeyKindSetup    = model.KeyKindSetup
	KeyKindUnknown  = model.KeyKindUnknown
)

type (
	InstallInput      = model.InstallInput
	InstallUpdate     = model.InstallUpdate
	InstallRequest    = model.InstallRequest
	BlockUpgrade      = model.BlockUpgrade
	App               = model.App
	AppInput          = model.AppInput
	AppWire           = model.AppWire
	AppPersonalSignin = model.AppPersonalSignin
	AppPeer           = model.AppPeer
	AppDependency     = model.AppDependency
	AppAsleep         = model.AppAsleep
	AppStopped        = model.AppStopped
	AppHostsInput     = model.AppHostsInput
	AppHealth         = model.AppHealth
	Incident          = model.Incident
	IncidentApp       = model.IncidentApp
	AppSecrets        = model.AppSecrets
	AppStatus         = model.AppStatus
	AppLogin          = model.AppLogin
	AppRevision       = model.AppRevision
	AppWithdrawn      = model.AppWithdrawn
	AppUpgradeInput   = model.AppUpgradeInput
	AppUpgrade        = model.AppUpgrade
	SetupSession      = model.SetupSession
	SetupSessionInput = model.SetupSessionInput
	TemplateWork      = model.TemplateWork
	TemplateQuota     = model.TemplateQuota
	TemplateApp       = model.TemplateApp
	TemplateEnv       = model.TemplateEnv
	TemplateHosts     = model.TemplateHosts
	BackupStatus      = model.BackupStatus
	BackupItem        = model.BackupItem
	BackupKey         = model.BackupKey
	BackupSnapshot    = model.BackupSnapshot
	Problem           = model.Problem
	LogEntry          = model.LogEntry
	AppLogLine        = model.AppLogLine
	AppLogs           = model.AppLogs
	AppLogQuery       = model.AppLogQuery
	AppLogGap         = model.AppLogGap
	AppTraffic        = model.AppTraffic
	AppTrafficPoint   = model.AppTrafficPoint
	AppTrafficMonth   = model.AppTrafficMonth
)

// Uploads of a website's files and template installs from the console
// (templates_upload.go).
type (
	UploadSkipped          = model.UploadSkipped
	UploadResult           = model.UploadResult
	TemplateInstallStart   = model.TemplateInstallStart
	TemplateInstallStarted = model.TemplateInstallStarted
	UploadSessionBegun     = model.UploadSessionBegun
	UploadPartReceived     = model.UploadPartReceived
	UploadCancelled        = model.UploadCancelled
	UploadOpenFile         = model.UploadOpenFile
)

const (
	UploadMaxFiles      = model.UploadMaxFiles
	UploadMaxFileBytes  = model.UploadMaxFileBytes
	UploadMaxTotalBytes = model.UploadMaxTotalBytes
	UploadMaxPathBytes  = model.UploadMaxPathBytes
	UploadMaxPathDepth  = model.UploadMaxPathDepth
	RequestedByMCP      = model.RequestedByMCP
	RequestedByConsole  = model.RequestedByConsole
	UploadSkipIgnored   = model.UploadSkipIgnored
	UploadSkipSecret    = model.UploadSkipSecret
	UploadSkipArchive   = model.UploadSkipArchive
	UploadBodyMargin    = model.UploadBodyMargin
	SeverityCritical    = model.SeverityCritical
	SeverityHigh        = model.SeverityHigh
	SeverityMedium      = model.SeverityMedium
	SeverityLow         = model.SeverityLow
	SeverityUnknown     = model.SeverityUnknown
)

// VulnerabilitySeverities are the severities, most severe first.
var VulnerabilitySeverities = model.VulnerabilitySeverities

// Personal sign-in for the building blocks (appaccounts_bundles.go).
type (
	BundleView           = model.BundleView
	BundleSigninSettings = model.BundleSigninSettings
)

// Environment: the settings and secrets of built components, and the team
// settings the console sends (model/env.go).
type (
	EnvVar       = model.EnvVar
	AppEnv       = model.AppEnv
	EnvChange    = model.EnvChange
	EnvPatch     = model.EnvPatch
	EnvVersion   = model.EnvVersion
	TeamSettings = model.TeamSettings
)

const (
	EnvNamePattern            = model.EnvNamePattern
	EnvMaxNameLen             = model.EnvMaxNameLen
	EnvMaxVars                = model.EnvMaxVars
	EnvMaxValueBytes          = model.EnvMaxValueBytes
	EnvMaxSetBytes            = model.EnvMaxSetBytes
	EnvKeepVersions           = model.EnvKeepVersions
	EnvCheckInterval          = model.EnvCheckInterval
	TeamSettingAISecretValues = model.TeamSettingAISecretValues
	EnvStateOK                = model.EnvStateOK
	EnvStateWriting           = model.EnvStateWriting
	EnvStateNotRead           = model.EnvStateNotRead
	EnvStateProblem           = model.EnvStateProblem
	EnvShownNameLen           = model.EnvShownNameLen
)

var (
	EnvReservedNames    = model.EnvReservedNames
	EnvReservedPrefixes = model.EnvReservedPrefixes
	SecretKeyWords      = model.SecretKeyWords
	TeamSettingDefaults = model.TeamSettingDefaults
	EnvNameTexts        = model.EnvNameTexts
)

// IsSecretName is model.IsSecretName.
func IsSecretName(name string) bool { return model.IsSecretName(name) }

// EnvNameProblem is model.EnvNameProblem.
func EnvNameProblem(name string, reserved []string) string {
	return model.EnvNameProblem(name, reserved)
}

// The environment on the box: what the gateway and the agent send each
// other (model/env_runtime.go).
type (
	EnvWorkItem = model.EnvWorkItem
	EnvWork     = model.EnvWork
	EnvValues   = model.EnvValues
	EnvReport   = model.EnvReport
)
