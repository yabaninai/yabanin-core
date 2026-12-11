package cli

import "testing"

// Shared fuzz targets for the seed postures this package records. Each hosts
// the seed sets of one gateway concern; a set keeps its own postures and fuzz
// function, and fuzz_seed_host_test.go says why the sets do not each run as
// a target of their own and why one corpus entry carries several postures.
// A new set joins the target of the concern it belongs to.

// FuzzGatewayPolicySeedPostures covers key scope, guard and rate-limit
// admission, the auth mode contract and the residual gateway behaviors; the
// policy wire, snapshot, startup and cache contracts; the policy registry
// wiring; the guard packs, shadow dispatch and dependency seams; and the
// upstream, credential-pool and reservation seams.
func FuzzGatewayPolicySeedPostures(f *testing.F) {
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
		fuzzSeedGatewayPolicyCacheRegime,
		fuzzSeedGatewayPolicyPreUpstream,
		fuzzSeedLabelPolicyCacheFallback,
		fuzzSeedLabelPolicyCacheRefresh,

		fuzzSeedPolicyRuntimeDecisions,
		fuzzSeedPolicyRuntimeReplay,
		fuzzSeedPolicyRuntimeSnapshots,

		fuzzGpGapDurable,
		fuzzGpGapGuards,
		fuzzGpGapShadow,
		fuzzGpGapShadowAdmin,
		fuzzGpGapPolicy,
		fuzzGpGapSeamsEgress,
		fuzzGpGapSeamsGuard,
		fuzzGpGapSeamsRandom,
		fuzzGpGapSeamsStream,
		fuzzGpGapSeamsPolicy,

		fuzzAdGapUpstream,
		fuzzAdGapCredPool,
		fuzzAdGapRateLimit,
		fuzzAdGapReservationDenials,
		fuzzAdGapReservation,
	)
}

// FuzzGatewayTrafficSeedPostures covers the chat admission ledger, the paid
// unary routes and buffered replies; the Messages and prompt rewrites, the
// native SSE relay and the client request modes; the native streaming tool
// gate and streaming policy boundaries; the streaming oracles; the realtime
// relay and the speech and transcription endpoints.
func FuzzGatewayTrafficSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedChatAdmission,
		fuzzSeedChatPaidRoutes,
		fuzzSeedChatReply,
		fuzzSeedPaidRouteRefusals,

		fuzzSeedClientRequestModes,
		fuzzSeedMessagesAncillaryContract,
		fuzzSeedNativeMessagesSeedRelay,
		fuzzSeedPatchLastMessageContent,
		fuzzSeedPromptExtraction,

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

		fuzzMpGapNative,
		fuzzMpGapPolicy,

		fuzzSeedStreamCache,
		fuzzSeedStreamRelay,
		fuzzSeedStreamTerminal,

		fuzzSeedRealtimeAdmission,
		fuzzSeedRealtimeRelay,
		fuzzSeedRealtimeTerminalHold,

		fuzzSeedAudioSpeechPipeline,
		fuzzSeedAudioTranscriptionsSeedScenarios,
	)
}

// FuzzGatewayInfrastructureSeedPostures covers the MCP backend (discovery,
// tool calls, audit and session keys) and the MCP credential flow; the guard
// packs, feature wiring, store and cache seams; native response delivery and
// the durable invocation outcomes; the budget, candidate, endpoint and
// storage boundaries; labels, events, cache and shutdown; and the batch
// routes, parser and store seam and the file routes and upload spool.
func FuzzGatewayInfrastructureSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSeedMcpBackendAudit,
		fuzzSeedMcpBackendSessionKeys,
		fuzzSeedMcpBackendToolCalls,
		fuzzSeedMcpCredsFlow,
		fuzzSeedMcpCredsLifecycle,
		fuzzSeedMcpCredsResolution,

		fuzzGwGapPacks,
		fuzzGwGapWiring,
		fuzzGwGapHTTP,
		fuzzGwGapStore,
		fuzzGwGapCache,

		fuzzRiGapResponses,
		fuzzRiGapRelay,
		fuzzRiGapInvocation,
		fuzzRiGapDB,

		fuzzSbGapBudgets,
		fuzzSbGapCandidates,
		fuzzSbGapEndpoints,
		fuzzSbGapStorage,

		fuzzMxGapLabels,
		fuzzMxGapEvents,
		fuzzMxGapCache,
		fuzzMxGapDrain,

		fuzzSeedBatchCreateRejectsInvalidBody,
		fuzzSeedBatchJSONL,
		fuzzSeedBatchLineRecorder,
		fuzzSeedBatchLineRunnerCancellation,
		fuzzSeedBatchObjectResponse,
		fuzzSeedBatchRoutesFailWhenStoreUnavailable,
		fuzzSeedBatchRoutesRejectMissingScope,
		fuzzSeedBatchStoreAdmission,
		fuzzSeedBatchStoreErrorWire,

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
