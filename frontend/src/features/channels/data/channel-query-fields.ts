export const CHANNEL_QUERY_FULL_NODE_SELECTION = `
          id
          createdAt
          updatedAt
          type
          baseURL
          websiteURL
          codexVideoReadEligible
          name
          status
          policies {
            stream
            apiKeyAutoDisableMode
            apiKeyAutoDisableRules { statusCodes keywordPatterns times action disableDurationMinutes disableUntilCron disableUntilTimezone }
          }
          credentials {
            apiKey
            apiKeys
            vertexApiKeys { projectID apiKey region }
            gcp {
              region
              projectID
              jsonData
            }
          }
          supportedModels
          autoSyncSupportedModels
          autoSyncModelPattern
          manualModels
          tags
          defaultTestModel
          settings {
            quotaRoutingMode
            globalPriority
            tagPriorities { tag priority }
            modelPriceMultiplier
            healthGateFailureThreshold
            streamFirstEventTimeoutSeconds
            nonStreamResponseTimeoutSeconds
            responsesTransportMode
            responsesHeartbeat
            responsesHandshakeLegacy
            disableSessionReuse
            adaptedCapabilities
            disabledEndpoints
            allowWebSearchTool
            allowImageGenerationTool
            responsesServiceTierOverride
            responsesTierSupport { fast ultrafast allowDowngrade }
            serviceTierBilling { enabled basis }
            modelContexts { modelId defaultContextWindow maxContextWindow }
            upstreamAddresses { id name url priority enabled }
            addressFailover
            extraModelPrefix
            modelMappings {
              from
              to
            }
            autoTrimedModelPrefixes
            hideOriginalModels
            hideMappedModels
            lowercaseModelId
            bodyOverrideOperations {
              op
              path
              from
              to
              value
              condition
              match {
                path
                eq
              }
              index
              splat
            }
            headerOverrideOperations {
              op
              path
              from
              to
              value
              condition
              match {
                path
                eq
              }
              index
              splat
            }
            proxy {
              type
              url
              username
              password
              disableConnectionReuse
            }
            transformOptions {
              codexPageContextCompatibility
              codexToolSearch
              responsesAudio
              responsesClientVideo
              responsesHostedVideo
              codexVideoRead
              forceArrayInstructions
              forceArrayInputs
              replaceDeveloperRoleWithSystem
              reasoningEffortMapping { from to }
            }
            passThroughUserAgent
            passThroughBody
            forceOneHourPromptCache
            rateLimit {
              rpm
              tpm
              maxConcurrent
              queueSize
              queueTimeoutMs
            }
            retryableStatusCodes
            retryableErrorPatterns {
              pattern
              regex
            }
            primaryApiFormat
            maxSingleChannelRetries
            apiKeyStrategy
            apiKeyRoundRobinSwitchAfter
            quotaRoutingMode
            protocolPolicy { allowedProtocols sameProtocolOnly }
            modelProtocols {
              model
              apiFormats
              enabled
            }
            providerQuota {
              ollama { authCookie }
              commandCode {
                authCookie
              }
            }
          }
          orderingWeight
          errorMessage
          remark
          defaultEndpoints {
            apiFormat
            path
            baseURL
            transport
            supportsWebSockets
            catalogURL
            catalogJSON
          }
          endpoints {
            apiFormat
            path
            baseURL
            transport
            supportsWebSockets
            catalogURL
            catalogJSON
          }
          disabledAPIKeys {
            key
            disabledAt
            errorCode
            reason
            expiresAt
          }
          healthGate { disabled openCount unstableCount }
          liveUsage { inFlight rpm }
          liveLimiterStats {
            inFlight
            waiting
            capacity
            queueSize
          }
          providerQuotaStatus {
            status
            nextResetAt
            ready
            quotaData
            providerType
            accountKey
          }
`;

export const CHANNEL_QUERY_LIST_NODE_BASE_SELECTION = `
          id
          createdAt
          updatedAt
          type
          baseURL
          websiteURL
          codexVideoReadEligible
          name
          status
          defaultTestModel
          errorMessage
          tags
          settings {
           globalPriority
           tagPriorities { tag priority }
            modelPriceMultiplier
            healthGateFailureThreshold
            streamFirstEventTimeoutSeconds
            nonStreamResponseTimeoutSeconds
            responsesTransportMode
            responsesHeartbeat
            responsesHandshakeLegacy
            disableSessionReuse
            adaptedCapabilities
            disabledEndpoints
            allowWebSearchTool
            allowImageGenerationTool
            responsesServiceTierOverride
            responsesTierSupport { fast ultrafast allowDowngrade }
            serviceTierBilling { enabled basis }
            modelContexts { modelId defaultContextWindow maxContextWindow }
            upstreamAddresses { id name url priority enabled }
            addressFailover
            forceOneHourPromptCache
            primaryApiFormat
            maxSingleChannelRetries
            apiKeyStrategy
            apiKeyRoundRobinSwitchAfter
            quotaRoutingMode
          }
          disabledAPIKeys {
            key
            disabledAt
            errorCode
            reason
            expiresAt
          }
          healthGate { disabled openCount unstableCount }
`;

export const CHANNEL_QUERY_SUPPORTED_MODELS_SELECTION = `
          supportedModels
`;

export const CHANNEL_QUERY_TAGS_SELECTION = `
          tags
`;

export const CHANNEL_QUERY_PROXY_SELECTION = `
          settings {
            quotaRoutingMode
            globalPriority
            tagPriorities { tag priority }
            modelPriceMultiplier
            healthGateFailureThreshold
            streamFirstEventTimeoutSeconds
            nonStreamResponseTimeoutSeconds
            responsesTransportMode
            responsesHeartbeat
            responsesHandshakeLegacy
            disableSessionReuse
            adaptedCapabilities
            disabledEndpoints
            allowWebSearchTool
            allowImageGenerationTool
            responsesServiceTierOverride
            responsesTierSupport { fast ultrafast allowDowngrade }
            serviceTierBilling { enabled basis }
            modelContexts { modelId defaultContextWindow maxContextWindow }
            upstreamAddresses { id name url priority enabled }
            addressFailover
            proxy {
              type
              url
              username
              password
              disableConnectionReuse
            }
          }
`;

export const CHANNEL_QUERY_ORDERING_WEIGHT_SELECTION = `
          orderingWeight
`;

export const CHANNEL_QUERY_LOAD_SELECTION = `
          liveUsage { inFlight rpm }
          settings {
            rateLimit { rpm tpm maxConcurrent queueSize queueTimeoutMs }
          }
          liveLimiterStats {
            inFlight
            waiting
            capacity
            queueSize
          }
`;

export const CHANNEL_QUERY_QUOTA_SELECTION = `
          providerQuotaStatus {
            status
            nextResetAt
            ready
            quotaData
            providerType
            accountKey
          }
`;
