package cli

import "testing"

// Shared fuzz targets for the seed sets this package records. A set keeps
// its own postures and fuzz function; fuzz_seed_host_test.go says why the
// sets do not each run as a target of their own and why one corpus entry
// carries several postures.
//
// The critical Go gate gives the package one fuzz budget for all of its
// targets, and a target spends a relink of the test binary and a replay of
// its whole corpus before its first generated input. Six targets keep every
// share large enough for that. A new set joins the target of its concern,
// and the targets are declared heaviest corpus first: the order they are
// listed in is the order the gate runs them.

// FuzzGatewayTrafficSeedPostures covers the chat admission ledger, the paid
// unary routes and buffered replies; the Messages and prompt rewrites, the
// native SSE relay and the client request modes; the native streaming tool
// gate and streaming policy boundaries; the streaming oracles and the stream
// attempt capture; the realtime relay and the speech and transcription
// endpoints.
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
		fuzzSeedStreamAttemptCapture,

		fuzzSeedRealtimeAdmission,
		fuzzSeedRealtimeRelay,
		fuzzSeedRealtimeTerminalHold,

		fuzzSeedAudioSpeechPipeline,
		fuzzSeedAudioTranscriptionsSeedScenarios,
		fuzzSeedNativeToolGateDualReading,
		fuzzSeedVerifiedChat,
		fuzzSeedVerticalStartup,
	)
}

// FuzzGatewayLifecycleSeedPostures covers the family 01 and family 02
// scenario corpora, with the family 02 boot lifecycle and auth session
// keys, and the models catalog.
func FuzzGatewayLifecycleSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzFamily02BootLifecycle,
		fuzzFamily02AuthSessionKeys,
		fuzzGatewayFamily01,
		fuzzModelsCatalog,
	)
}

// FuzzGatewayPolicySeedPostures covers key scope, guard and rate-limit
// admission, the auth mode contract and the residual gateway behaviors; the
// policy wire, snapshot, startup and cache contracts; the policy registry
// wiring; the guard packs, shadow dispatch and dependency seams; the
// upstream, credential-pool and reservation seams; the pack service budget;
// and the operator unit price snapshot.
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
		fuzzSeedPackServiceBudget,
		fuzzSeedUnitPricing,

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

		fuzzGpStartupRoot,
		fuzzGpStartupRevisions,
		fuzzGpBootstrapIdentity,
	)
}

// FuzzGatewayInfrastructureSeedPostures covers the MCP backend (discovery,
// tool calls, audit and session keys) and the MCP credential flow; the
// guard packs, feature wiring, store and cache seams; native response
// delivery and the durable invocation outcomes; the budget, candidate,
// endpoint and storage boundaries; the pack service transport, hop
// accounting, activation and pinned programs; labels, events, cache and
// shutdown; the
// batch routes, parser and store seam and the file routes and upload spool;
// the upstream provider surfaces (A2A send, native provider errors, paid
// completion responses, embeddings and image handlers); and model routing
// decisions and router wiring.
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

		fuzzSeedPackServiceTransport,
		fuzzSeedPackServiceAccounting,
		fuzzSeedPackServiceActivation,
		fuzzSeedPackServicePrograms,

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

		fuzzA2ASend,
		fuzzNativeProviderError,
		fuzzPaidCompletionResponse,
		fuzzEmbeddingsHappyPathForwarding,
		fuzzImagesGenerationsHappyPathPromptForwarding,

		fuzzRoutingDecision,
		fuzzGatewayRouterWiring,
	)
}

// FuzzGatewayStreamSeedPostures covers the SSE tool-call gate and the
// tool-gate JSON, the chunk-split drain, the trace event delivery, and the
// usage accounting, settlement and response-history contracts.
func FuzzGatewayStreamSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzSSEToolGate,
		fuzzToolGateJSON,
		fuzzDrainChunkSplits,
		fuzzTraceEventDelivery,

		fuzzUsageAccounting,
		fuzzEnsureStreamUsageAccounting,
		fuzzUsageSettlementFacts,
		fuzzResponseHistoryDelivery,
	)
}

// FuzzGatewayRequestSeedPostures covers the request-parse contract, the
// endpoint and builtin-tool usage parsers, the endpoint resolution and the
// reasoning-effort injection.
func FuzzGatewayRequestSeedPostures(f *testing.F) {
	fuzzSeedTarget(f,
		fuzzRequestParseContract,
		fuzzEndpointUsageParsers,
		fuzzBuiltinTools,
		fuzzEndpointFrom,
		fuzzInjectReasoningEffort,
	)
}
