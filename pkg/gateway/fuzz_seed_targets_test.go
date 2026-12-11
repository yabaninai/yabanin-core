package cli

import "testing"

// Shared fuzz targets, one per gateway area. Each hosts the seed sets of
// its area; a set keeps its own seeds and fuzz function, and
// fuzz_seed_host_test.go says why the sets do not each run as a target of
// their own. A new set joins the list of the area it belongs to.

// FuzzAdmissionSeedPostures covers key scope, guard and rate-limit
// admission, the auth mode contract and the residual gateway behaviors.
func FuzzAdmissionSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedAdmissionHelpers,
		fuzzSeedAuthContract,
		fuzzSeedGuardAdmission,
		fuzzSeedGuardPackRuntimeProbe,
		fuzzSeedPaidUnaryRouteWire,
		fuzzSeedRateLimitAdmissionWire,
		fuzzSeedScopeKeys,
		fuzzSeedScopeWiring,
		fuzzSeedSmallResiduals,
	)
}

// FuzzAudioSeedPostures covers the speech and transcription endpoints.
func FuzzAudioSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedAudioSpeechPipeline,
		fuzzSeedAudioTranscriptionsSeedScenarios,
	)
}

// FuzzBatchSeedPostures covers the batch routes, parser and store seam.
func FuzzBatchSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedBatchCreateRejectsInvalidBody,
		fuzzSeedBatchJSONL,
		fuzzSeedBatchLineRecorder,
		fuzzSeedBatchLineRunnerCancellation,
		fuzzSeedBatchObjectResponse,
		fuzzSeedBatchRoutesFailWhenStoreUnavailable,
		fuzzSeedBatchRoutesRejectMissingScope,
		fuzzSeedBatchStoreAdmission,
		fuzzSeedBatchStoreErrorWire,
	)
}

// FuzzChatSeedPostures covers the chat admission ledger: refusals before
// dispatch against failures after a provider was paid, the paid unary
// routes and buffered replies.
func FuzzChatSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedChatAdmission,
		fuzzSeedChatPaidRoutes,
		fuzzSeedChatReply,
		fuzzSeedPaidRouteRefusals,
	)
}

// FuzzFileSeedPostures covers the file routes and upload spool.
func FuzzFileSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedFileListLimit,
		fuzzSeedFileObjectResponse,
		fuzzSeedFileRoutesAdmission,
		fuzzSeedFileSpoolReadBack,
		fuzzSeedFileStoreErrorWire,
		fuzzSeedFileUploadEnvelopeRejection,
		fuzzSeedFileUploadMalformedNextPart,
		fuzzSeedFileUploadSpoolOnRejection,
		fuzzSeedFileUploadTruncatedPart,
	)
}

// FuzzMcpSeedPostures covers the MCP backend (discovery, tool calls,
// audit and session keys) and the MCP credential flow.
func FuzzMcpSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedMcpBackendAudit,
		fuzzSeedMcpBackendSessionKeys,
		fuzzSeedMcpBackendToolCalls,
		fuzzSeedMcpCredsFlow,
		fuzzSeedMcpCredsLifecycle,
		fuzzSeedMcpCredsResolution,
	)
}

// FuzzMessagesSeedPostures covers the Messages and prompt rewrites, the
// native SSE relay and the client request modes.
func FuzzMessagesSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedClientRequestModes,
		fuzzSeedMessagesAncillaryContract,
		fuzzSeedNativeMessagesSeedRelay,
		fuzzSeedPatchLastMessageContent,
		fuzzSeedPromptExtraction,
	)
}

// FuzzNativeToolGateSeedPostures covers the native streaming tool gate.
func FuzzNativeToolGateSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedNativeToolGateActivationScan,
		fuzzSeedNativeToolGateBuffered,
		fuzzSeedNativeToolGateCancelAfterPing,
		fuzzSeedNativeToolGateCutStream,
		fuzzSeedNativeToolGateFoldedData,
		fuzzSeedNativeToolGateLogName,
		fuzzSeedNativeToolGateMalformedIndex,
		fuzzSeedNativeToolGateMessageEnvelope,
		fuzzSeedNativeToolGateRemarshalFailure,
		fuzzSeedNativeToolGateStartOnly,
		fuzzSeedNativeToolGateStream,
		fuzzSeedNativeToolGateTerminalType,
	)
}

// FuzzPolicyRuntimeSeedPostures covers the policy registry wiring: startup
// and reload snapshots, request decisions and stream-stage enforcement.
func FuzzPolicyRuntimeSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedPolicyRuntimeDecisions,
		fuzzSeedPolicyRuntimeReplay,
		fuzzSeedPolicyRuntimeSnapshots,
	)
}

// FuzzPolicySeedPostures covers the policy wire, snapshot, startup and
// cache contracts and the label-policy cache.
func FuzzPolicySeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedGatewayPolicyCacheRegime,
		fuzzSeedGatewayPolicyPreUpstream,
		fuzzSeedLabelPolicyCacheFallback,
		fuzzSeedLabelPolicyCacheRefresh,
		fuzzSeedPolicyCompressBlockRejectsInvalidHint,
		fuzzSeedPolicyDisabledPassThrough,
		fuzzSeedPolicyHookSeedReplay,
		fuzzSeedPolicyMutatedWireRefusal,
		fuzzSeedPolicyPositiveEditSeed,
		fuzzSeedPolicyProjectionShape,
		fuzzSeedPolicyRuntimeConstruction,
		fuzzSeedPolicySnapshotFingerprint,
		fuzzSeedPolicySnapshotRejectsInvalidRefresh,
		fuzzSeedPolicySnapshotTTLWithDegradedVersionTracking,
		fuzzSeedPolicySnapshotVersionChurn,
		fuzzSeedPolicyStrictWireObject,
		fuzzSeedPolicyStrictWireObjectRejectsMalformedInput,
		fuzzSeedResolvePolicyColdFailureMode,
		fuzzSeedResolvePolicyMode,
	)
}

// FuzzRealtimeSeedPostures covers the realtime upgrade refusal, the SSE
// relay and the terminal suffix hold.
func FuzzRealtimeSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedRealtimeAdmission,
		fuzzSeedRealtimeRelay,
		fuzzSeedRealtimeTerminalHold,
	)
}

// FuzzStreamSeedPostures covers the streaming oracles: bytes delivered to
// the client, the completion retained for replay and the durable outcome.
func FuzzStreamSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedStreamCache,
		fuzzSeedStreamRelay,
		fuzzSeedStreamTerminal,
	)
}
