package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	copilot "github.com/github/copilot-sdk/go"

	"github.com/alvinunreal/tmuxai/config"
	"github.com/alvinunreal/tmuxai/logger"
	"google.golang.org/genai"

	bedrockruntime "github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
)

// AiClient represents an AI client for interacting with OpenAI-compatible APIs including Azure OpenAI
type AiClient struct {
	config       *config.Config
	configMgr    *Manager // To access model configuration methods
	client       *http.Client
	geminiClient *genai.Client
	geminiMu     sync.Mutex

	// GitHub Copilot SDK client (wraps the copilot CLI subprocess)
	copilotClient *copilot.Client
	copilotToken  string
	copilotMu     sync.Mutex

	// AWS Bedrock runtime client
	bedrockClient *bedrockruntime.Client
	bedrockKey    string // cache key: region|profile
	bedrockMu     sync.Mutex
}

// Message represents a chat message
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// Reasoning carries the model's chain-of-thought when the provider returns
	// it (vLLM/OpenRouter use "reasoning", some providers use "reasoning_content").
	Reasoning string `json:"reasoning,omitempty"`
	// ReasoningContent is the alternate field name used by some providers.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// ReasoningText returns the model's chain-of-thought, whichever field the
// provider populated.
func (m Message) ReasoningText() string {
	if m.Reasoning != "" {
		return m.Reasoning
	}
	return m.ReasoningContent
}

// AIResult holds a model reply and its chain-of-thought (when the provider
// returns one).
type AIResult struct {
	Content   string
	Reasoning string
}

// ChatCompletionRequest represents a request to the chat completion API
type ChatCompletionRequest struct {
	Model    string    `json:"model,omitempty"`
	Messages []Message `json:"messages"`
}

// ChatCompletionChoice represents a choice in the chat completion response
type ChatCompletionChoice struct {
	Index   int     `json:"index"`
	Message Message `json:"message"`
}

// ChatCompletionResponse represents a response from the chat completion API
type ChatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Choices []ChatCompletionChoice `json:"choices"`
}

// Responses API Types

// ResponseInput represents the input for the Responses API
type ResponseInput interface{}

// ResponseContent represents content in the Responses API
type ResponseContent struct {
	Type        string        `json:"type"`
	Text        string        `json:"text,omitempty"`
	Annotations []interface{} `json:"annotations,omitempty"`
}

// ResponseOutputItem represents an output item in the Responses API
type ResponseOutputItem struct {
	ID      string            `json:"id"`
	Type    string            `json:"type"`             // "message", "reasoning", "function_call", etc.
	Status  string            `json:"status,omitempty"` // "completed", "in_progress", etc.
	Content []ResponseContent `json:"content,omitempty"`
	Role    string            `json:"role,omitempty"` // "assistant", "user", etc.
	Summary []interface{}     `json:"summary,omitempty"`
}

// ResponseRequest represents a request to the Responses API
type ResponseRequest struct {
	Model              string                 `json:"model"`
	Input              ResponseInput          `json:"input"`
	Instructions       string                 `json:"instructions,omitempty"`
	Tools              []interface{}          `json:"tools,omitempty"`
	PreviousResponseID string                 `json:"previous_response_id,omitempty"`
	Store              bool                   `json:"store,omitempty"`
	Include            []string               `json:"include,omitempty"`
	Text               map[string]interface{} `json:"text,omitempty"` // for structured outputs
}

// Response represents a response from the Responses API
type Response struct {
	ID         string               `json:"id"`
	Object     string               `json:"object"`
	CreatedAt  int64                `json:"created_at"`
	Model      string               `json:"model"`
	Output     []ResponseOutputItem `json:"output"`
	OutputText string               `json:"output_text,omitempty"`
	Error      *ResponseError       `json:"error,omitempty"`
	Usage      *ResponseUsage       `json:"usage,omitempty"`
}

// ResponseError represents an error in the Responses API
type ResponseError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

// ResponseUsage represents token usage in the Responses API
type ResponseUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
	TotalTokens     int `json:"total_tokens"`
}

func NewAiClient(cfg *config.Config) *AiClient {
	return &AiClient{
		config: cfg,
		client: &http.Client{},
	}
}

// SetConfigManager sets the configuration manager for accessing model configurations
func (c *AiClient) SetConfigManager(mgr *Manager) {
	c.configMgr = mgr
}

// getOrCreateCopilotClient returns the cached Copilot SDK client, creating it if necessary.
func (c *AiClient) getOrCreateCopilotClient(githubToken string) (*copilot.Client, error) {
	c.copilotMu.Lock()
	defer c.copilotMu.Unlock()

	// Reuse the cached client only if it was created with the same GitHub token.
	if c.copilotClient != nil && c.copilotToken == githubToken {
		return c.copilotClient, nil
	}

	opts := &copilot.ClientOptions{
		LogLevel: "warning", // copilot CLI 1.x uses "warning" not "warn"
	}
	if githubToken != "" {
		opts.GitHubToken = githubToken
	}

	cl := copilot.NewClient(opts)
	c.copilotClient = cl
	c.copilotToken = githubToken
	return cl, nil
}

// buildCopilotPrompt converts a slice of Messages into copilot-sdk/go required prompt format
func buildCopilotPrompt(messages []Message) (prompt string, systemInstruction string, err error) {
	if len(messages) == 0 {
		return "", "", fmt.Errorf("no messages provided")
	}

	var conversationLines []string
	for i, msg := range messages {
		switch {
		case i == 0 && msg.Role == "system":
			systemInstruction = msg.Content
		case msg.Role == "user":
			conversationLines = append(conversationLines, "User: "+msg.Content)
		case msg.Role == "assistant":
			conversationLines = append(conversationLines, "Assistant: "+msg.Content)
		}
	}

	prompt = strings.Join(conversationLines, "\n\n")
	if prompt == "" {
		return "", "", fmt.Errorf("no user/assistant messages to send")
	}
	return prompt, systemInstruction, nil
}

// CopilotGenerateContent sends via the copilot-sdk/go, converts the conversation history into a single-turn prompt
func (c *AiClient) CopilotGenerateContent(ctx context.Context, messages []Message, model string) (AIResult, error) {
	// Resolve auth token and model from config
	var githubToken string
	if c.configMgr != nil {
		if mc, exists := c.configMgr.GetCurrentModelConfig(); exists && mc.Provider == "github-copilot" {
			githubToken = mc.APIKey
		}
	}

	cl, err := c.getOrCreateCopilotClient(githubToken)
	if err != nil {
		return AIResult{}, fmt.Errorf("failed to create Copilot client: %w", err)
	}

	prompt, systemInstruction, err := buildCopilotPrompt(messages)
	if err != nil {
		return AIResult{}, err
	}

	// Build session config
	sessionCfg := &copilot.SessionConfig{
		ClientName:          "tmuxai/" + Version,
		Model:               model,
		OnPermissionRequest: copilot.PermissionHandler.ApproveAll,
		// Disable infinite sessions — we want a lightweight one-shot session
		InfiniteSessions: &copilot.InfiniteSessionConfig{
			Enabled: copilot.Bool(false),
		},
	}
	if systemInstruction != "" {
		sessionCfg.SystemMessage = &copilot.SystemMessageConfig{
			Mode:    "replace",
			Content: systemInstruction,
		}
	}

	logger.Debug("Creating Copilot session with model: %s", model)

	session, err := cl.CreateSession(ctx, sessionCfg)
	if err != nil {
		return AIResult{}, fmt.Errorf("failed to create Copilot session: %w", err)
	}
	defer func() {
		if dErr := session.Disconnect(); dErr != nil {
			logger.Debug("Copilot session disconnect: %v", dErr)
		}
	}()

	logger.Debug("Sending Copilot prompt (%d chars)", len(prompt))

	event, err := session.SendAndWait(ctx, copilot.MessageOptions{Prompt: prompt})
	if err != nil {
		return AIResult{}, fmt.Errorf("copilot request failed: %w", err)
	}

	if event == nil {
		return AIResult{}, fmt.Errorf("no response content returned from Copilot (model: %s)", model)
	}

	msgData, ok := event.Data.(*copilot.AssistantMessageData)
	if !ok {
		return AIResult{}, fmt.Errorf("unexpected event data type from Copilot (model: %s): %T", model, event.Data)
	}

	responseText := msgData.Content
	logger.Debug("Received Copilot response (%d characters)", len(responseText))
	return AIResult{Content: responseText}, nil
}

// determineAPIType determines which API to use based on the model and configuration
func (c *AiClient) determineAPIType(model string) string {
	// If we have a config manager, try to get the current model configuration
	if c.configMgr != nil {
		if modelConfig, exists := c.configMgr.GetCurrentModelConfig(); exists {
			switch modelConfig.Provider {
			case "openai":
				return "responses"
			case "azure":
				return "azure"
			case "openrouter":
				return "openrouter"
			case "gemini":
				return "gemini"
			case "github-copilot":
				return "github-copilot"
			case "bedrock":
				return "bedrock"
			default:
				return "openrouter"
			}
		}
	}

	// Fallback to legacy configuration
	// If OpenAI API key is configured, use Responses API
	if c.config.OpenAI.APIKey != "" {
		return "responses"
	}

	// If Azure OpenAI is configured, use Azure Chat Completions
	if c.config.AzureOpenAI.APIKey != "" {
		return "azure"
	}

	// Default to OpenRouter Chat Completions
	return "openrouter"
}

// GetResponseFromChatMessages gets a response from the AI based on chat messages
func (c *AiClient) GetResponseFromChatMessages(ctx context.Context, chatMessages []ChatMessage, model string) (AIResult, error) {
	// Convert chat messages to AI client format
	aiMessages := []Message{}

	for i, msg := range chatMessages {
		var role string

		if i == 0 && !msg.FromUser {
			role = "system"
		} else if msg.FromUser {
			role = "user"
		} else {
			role = "assistant"
		}

		aiMessages = append(aiMessages, Message{
			Role:    role,
			Content: msg.Content,
		})
	}

	logger.Info("Sending %d messages to AI using model: %s", len(aiMessages), model)

	// Determine which API to use
	apiType := c.determineAPIType(model)
	logger.Debug("Using API type: %s for model: %s", apiType, model)

	// Route to appropriate API
	var result AIResult
	var err error

	switch apiType {
	case "responses":
		result, err = c.Response(ctx, aiMessages, model)
	case "azure":
		result, err = c.ChatCompletion(ctx, aiMessages, model)
	case "openrouter":
		result, err = c.ChatCompletion(ctx, aiMessages, model)
	case "github-copilot":
		result, err = c.CopilotGenerateContent(ctx, aiMessages, model)
	case "gemini":
		result, err = c.GeminiGenerateContent(ctx, aiMessages, model)
	case "bedrock":
		var bedrockCfg config.ModelConfig
		if c.configMgr != nil {
			if mc, exists := c.configMgr.GetCurrentModelConfig(); exists && mc.Provider == "bedrock" {
				bedrockCfg = mc
			}
		}
		result, err = c.BedrockConverse(ctx, aiMessages, model, bedrockCfg)
	default:
		return AIResult{}, fmt.Errorf("unknown API type: %s", apiType)
	}

	if err != nil {
		return AIResult{}, err
	}

	return result, nil
}

// applyCustomHeaders sets user-configured HTTP headers on an outgoing API request.
// Empty/whitespace-only header names are skipped.
func applyCustomHeaders(req *http.Request, headers map[string]string) {
	for k, v := range headers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		req.Header.Set(key, v)
	}
}

// ChatCompletion sends a chat completion request to the OpenRouter API
func (c *AiClient) ChatCompletion(ctx context.Context, messages []Message, model string) (AIResult, error) {
	reqBody := ChatCompletionRequest{
		Model:    model,
		Messages: messages,
	}

	// Get model configuration
	var provider string
	var apiKey string
	var baseURL string
	var apiBase string
	var apiVersion string
	var deploymentName string
	var customHeaders map[string]string

	// Try to get model configuration
	if c.configMgr != nil {
		if modelConfig, exists := c.configMgr.GetCurrentModelConfig(); exists {
			provider = modelConfig.Provider
			apiKey = modelConfig.APIKey
			baseURL = modelConfig.BaseURL
			apiBase = modelConfig.APIBase
			apiVersion = modelConfig.APIVersion
			deploymentName = modelConfig.DeploymentName
			customHeaders = modelConfig.Headers
		}
	}

	// Fallback to legacy configuration if no model config found
	if provider == "" {
		if c.config.AzureOpenAI.APIKey != "" {
			provider = "azure"
			apiKey = c.config.AzureOpenAI.APIKey
			apiBase = c.config.AzureOpenAI.APIBase
			apiVersion = c.config.AzureOpenAI.APIVersion
			deploymentName = c.config.AzureOpenAI.DeploymentName
		} else if c.config.OpenRouter.APIKey != "" {
			provider = "openrouter"
			apiKey = c.config.OpenRouter.APIKey
			baseURL = c.config.OpenRouter.BaseURL
		}
	}

	// determine endpoint and headers based on configuration
	var url string
	var apiKeyHeader string

	if provider == "azure" {
		// Use Azure OpenAI endpoint
		base := strings.TrimSuffix(apiBase, "/")
		url = fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
			base,
			deploymentName,
			apiVersion)
		apiKeyHeader = "api-key"

		// Azure endpoint doesn't expect model in body
		reqBody.Model = ""
	} else {
		// default OpenRouter/OpenAI compatible endpoint
		if baseURL == "" {
			baseURL = c.config.OpenRouter.BaseURL
		}
		base := strings.TrimSuffix(baseURL, "/")
		url = base + "/chat/completions"
		apiKeyHeader = "Authorization"
		apiKey = "Bearer " + apiKey
	}

	reqJSON, err := json.Marshal(reqBody)
	if err != nil {
		logger.Error("Failed to marshal request: %v", err)
		return AIResult{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(reqJSON))
	if err != nil {
		logger.Error("Failed to create request: %v", err)
		return AIResult{}, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(apiKeyHeader, apiKey)

	req.Header.Set("HTTP-Referer", "https://github.com/alvinunreal/tmuxai")
	req.Header.Set("X-Title", "TmuxAI")
	applyCustomHeaders(req, customHeaders)

	// Log the request details for debugging before sending
	logger.Debug("Sending API request to: %s with model: %s", url, model)

	// Send the request
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return AIResult{}, fmt.Errorf("request canceled: %w", ctx.Err())
		}
		logger.Error("Failed to send request: %v", err)
		return AIResult{}, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Read the response
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		logger.Error("Failed to read response: %v", err)
		return AIResult{}, fmt.Errorf("failed to read response: %w", err)
	}

	// Log the raw response for debugging
	logger.Debug("API response status: %d, response size: %d bytes", resp.StatusCode, len(body))

	// Check for errors
	if resp.StatusCode != http.StatusOK {
		logger.Error("API returned error: %s", body)
		return AIResult{}, fmt.Errorf("API returned error: %s", body)
	}

	// Parse the response
	var completionResp ChatCompletionResponse
	if err := json.Unmarshal(body, &completionResp); err != nil {
		logger.Error("Failed to unmarshal response: %v, body: %s", err, body)
		return AIResult{}, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// Return the response content
	if len(completionResp.Choices) > 0 {
		msg := completionResp.Choices[0].Message
		logger.Debug("Received AI response (%d characters): %s", len(msg.Content), msg.Content)
		if reasoning := msg.ReasoningText(); reasoning != "" {
			logger.Debug("Received AI reasoning (%d characters): %s", len(reasoning), reasoning)
		}
		return AIResult{Content: msg.Content, Reasoning: msg.ReasoningText()}, nil
	}

	// Enhanced error for no completion choices
	logger.Error("No completion choices returned. Raw response: %s", string(body))
	return AIResult{}, fmt.Errorf("no completion choices returned (model: %s, status: %d)", model, resp.StatusCode)
}

// Response sends a request to the OpenAI Responses API
func (c *AiClient) Response(ctx context.Context, messages []Message, model string) (AIResult, error) {
	// Convert messages to Responses API format
	var input ResponseInput
	var instructions string

	if len(messages) == 0 {
		return AIResult{}, fmt.Errorf("no messages provided")
	}

	// Check if first message is a system message
	if messages[0].Role == "system" {
		instructions = messages[0].Content
		if len(messages) > 1 {
			input = messages[1:]
		} else {
			// Only system message provided, no user input
			return AIResult{}, fmt.Errorf("only system message provided, no user message to process")
		}
	} else {
		input = messages
	}

	reqBody := ResponseRequest{
		Model:        model,
		Input:        input,
		Instructions: instructions,
		Store:        false, // Default to stateless for better control over API usage and costs
	}

	// Get model configuration for OpenAI
	var apiKey string
	var baseURL string
	var customHeaders map[string]string

	// Try to get model configuration
	if c.configMgr != nil {
		if modelConfig, exists := c.configMgr.GetCurrentModelConfig(); exists && modelConfig.Provider == "openai" {
			apiKey = modelConfig.APIKey
			baseURL = modelConfig.BaseURL
			customHeaders = modelConfig.Headers
		}
	}

	// Fallback to legacy configuration
	if apiKey == "" {
		apiKey = c.config.OpenAI.APIKey
	}

	if baseURL == "" {
		baseURL = c.config.OpenAI.BaseURL
	}

	baseURL = strings.TrimSuffix(baseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	url := baseURL + "/responses"

	reqJSON, err := json.Marshal(reqBody)
	if err != nil {
		logger.Error("Failed to marshal Responses API request: %v", err)
		return AIResult{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(reqJSON))
	if err != nil {
		logger.Error("Failed to create Responses API request: %v", err)
		return AIResult{}, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	req.Header.Set("HTTP-Referer", "https://github.com/alvinunreal/tmuxai")
	req.Header.Set("X-Title", "TmuxAI")
	applyCustomHeaders(req, customHeaders)

	// Log the request details for debugging before sending
	logger.Debug("Sending Responses API request to: %s with model: %s", url, model)

	// Send the request
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return AIResult{}, fmt.Errorf("request canceled: %w", ctx.Err())
		}
		logger.Error("Failed to send Responses API request: %v", err)
		return AIResult{}, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Read the response
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		logger.Error("Failed to read Responses API response: %v", err)
		return AIResult{}, fmt.Errorf("failed to read response: %w", err)
	}

	// Log the raw response for debugging
	logger.Debug("Responses API response status: %d, response size: %d bytes", resp.StatusCode, len(body))

	// Check for errors
	if resp.StatusCode != http.StatusOK {
		logger.Error("Responses API returned error: %s", body)
		return AIResult{}, fmt.Errorf("API returned error: %s", body)
	}

	// Parse the response
	var response Response
	if err := json.Unmarshal(body, &response); err != nil {
		logger.Error("Failed to unmarshal Responses API response: %v, body: %s", err, body)
		return AIResult{}, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// Check for API errors in response body
	if response.Error != nil {
		logger.Error("Responses API returned error: %s", response.Error.Message)
		return AIResult{}, fmt.Errorf("API error: %s", response.Error.Message)
	}

	// Collect reasoning from "reasoning" output items (chain-of-thought)
	var reasoning string
	for _, item := range response.Output {
		if item.Type == "reasoning" {
			for _, content := range item.Content {
				if content.Text != "" {
					reasoning += content.Text
				}
			}
		}
	}

	// Return the response content
	if response.OutputText != "" {
		logger.Debug("Received Responses API response (%d characters): %s", len(response.OutputText), response.OutputText)
		return AIResult{Content: response.OutputText, Reasoning: reasoning}, nil
	}

	// If no output_text, extract from message items
	for _, item := range response.Output {
		if item.Type == "message" && item.Status == "completed" {
			for _, content := range item.Content {
				if (content.Type == "output_text" || content.Type == "text") && content.Text != "" {
					logger.Debug("Received Responses API response from output items (%d characters): %s", len(content.Text), content.Text)
					return AIResult{Content: content.Text, Reasoning: reasoning}, nil
				}
			}
		}
	}

	// Enhanced error for no response content
	logger.Error("No response content returned. Raw response: %s", string(body))
	return AIResult{}, fmt.Errorf("no response content returned (model: %s, status: %d)", model, resp.StatusCode)
}

// getOrCreateGeminiClient creates or returns the cached Gemini client
func (c *AiClient) getOrCreateGeminiClient(ctx context.Context, apiKey string) (*genai.Client, error) {
	c.geminiMu.Lock()
	defer c.geminiMu.Unlock()

	if c.geminiClient != nil {
		return c.geminiClient, nil
	}

	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey:  apiKey,
		Backend: genai.BackendGeminiAPI,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create Gemini client: %w", err)
	}

	c.geminiClient = client
	return client, nil
}

// GeminiGenerateContent sends a request to the Gemini API using the go-genai SDK
func (c *AiClient) GeminiGenerateContent(ctx context.Context, messages []Message, model string) (AIResult, error) {
	if len(messages) == 0 {
		return AIResult{}, fmt.Errorf("no messages provided")
	}

	// Get API key from model configuration
	var apiKey string
	if c.configMgr != nil {
		if modelConfig, exists := c.configMgr.GetCurrentModelConfig(); exists && modelConfig.Provider == "gemini" {
			apiKey = modelConfig.APIKey
		}
	}

	if apiKey == "" {
		return AIResult{}, fmt.Errorf("gemini API key not configured")
	}

	// Get or create Gemini client
	client, err := c.getOrCreateGeminiClient(ctx, apiKey)
	if err != nil {
		return AIResult{}, err
	}

	// Convert messages to Gemini format
	var systemInstruction *genai.Content
	var contents []*genai.Content

	for _, msg := range messages {
		if msg.Role == "system" {
			// System instruction is handled separately in Gemini
			systemInstruction = &genai.Content{
				Parts: []*genai.Part{{Text: msg.Content}},
			}
			continue
		}

		// Map roles: user -> user, assistant -> model
		role := msg.Role
		if role == "assistant" {
			role = "model"
		}

		contents = append(contents, &genai.Content{
			Role:  role,
			Parts: []*genai.Part{{Text: msg.Content}},
		})
	}

	if len(contents) == 0 {
		return AIResult{}, fmt.Errorf("no user/assistant messages to send")
	}

	// Build generation config
	config := &genai.GenerateContentConfig{}
	if systemInstruction != nil {
		config.SystemInstruction = systemInstruction
	}

	logger.Debug("Sending Gemini API request with model: %s, %d messages", model, len(contents))

	// Call the Gemini API
	result, err := client.Models.GenerateContent(ctx, model, contents, config)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return AIResult{}, fmt.Errorf("request canceled: %w", ctx.Err())
		}
		logger.Error("Failed to generate content with Gemini: %v", err)
		return AIResult{}, fmt.Errorf("gemini API error: %w", err)
	}

	// Extract text from response
	responseText := result.Text()
	if responseText == "" {
		// Try to extract from candidates directly
		if len(result.Candidates) > 0 && result.Candidates[0].Content != nil {
			for _, part := range result.Candidates[0].Content.Parts {
				if part.Text != "" {
					responseText = part.Text
					break
				}
			}
		}
	}

	if responseText == "" {
		logger.Error("No response text returned from Gemini")
		return AIResult{}, fmt.Errorf("no response content returned from Gemini (model: %s)", model)
	}

	logger.Debug("Received Gemini response (%d characters)", len(responseText))
	return AIResult{Content: responseText}, nil
}

func debugChatMessages(chatMessages []ChatMessage, response string) {

	timestamp := time.Now().Format("20060102-150405")
	configDir, _ := config.GetConfigDir()

	debugDir := fmt.Sprintf("%s/debug", configDir)
	if _, err := os.Stat(debugDir); os.IsNotExist(err) {
		_ = os.Mkdir(debugDir, 0755)
	}

	debugFileName := fmt.Sprintf("%s/debug-%s.txt", debugDir, timestamp)

	file, err := os.Create(debugFileName)
	if err != nil {
		logger.Error("Failed to create debug file: %v", err)
		return
	}
	defer func() { _ = file.Close() }()

	_, _ = file.WriteString("==================    SENT CHAT MESSAGES ==================\n\n")

	for i, msg := range chatMessages {
		role := "assistant"
		if msg.FromUser {
			role = "user"
		}
		if i == 0 && !msg.FromUser {
			role = "system"
		}
		timeStr := msg.Timestamp.Format(time.RFC3339)

		_, _ = fmt.Fprintf(file, "Message %d: Role=%s, Time=%s\n", i+1, role, timeStr)
		_, _ = fmt.Fprintf(file, "Content:\n%s\n\n", msg.Content)
	}

	_, _ = file.WriteString("==================    RECEIVED RESPONSE ==================\n\n")
	_, _ = file.WriteString(response)
	_, _ = file.WriteString("\n\n==================    END DEBUG ==================\n")
}
