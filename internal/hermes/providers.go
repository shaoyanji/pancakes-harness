package hermes

type provider struct {
	name, model, baseURL, keyEnv string
	stream, paid                 bool
}

// Top-level fallback_providers, in order, from shaoyanji/nixconfig
// modules/user/ai/hermes-persona/config.yaml at f97efe03bcdf49b979fd73747d01514d69118204.
// Custom providers use short names for reporting. Native NVIDIA and OpenRouter
// use the bindings in zeroclaw.nix. Nous requires an explicit environment key
// here because this client does not access the Hermes OAuth store.
func fallbackProviders() []provider {
	return []provider{
		{name: "orcarouter", model: "deepseek/deepseek-v4.1-flash-free", baseURL: "https://api.orcarouter.ai/v1", keyEnv: "ORCAROUTER_API_KEY"},
		{name: "openference", model: "DeepSeek-V4.1-Flash-1017-Free", baseURL: "https://api.openference.com/v1", keyEnv: "OPENFERENCE_API_KEY", stream: true},
		{name: "runcrate", model: "deepseek-ai/DeepSeek-V4.1-Flash", baseURL: "https://api.runcrate.ai/v1", keyEnv: "RUNCRATE_API_KEY"},
		{name: "lebrel", model: "lebrel/deepseek-v4.1-flash-uncensored", baseURL: "https://attested.lebrel.ai/v1", keyEnv: "LEBREL_API_KEY"},
		{name: "explabs", model: "gpt-6-luna", baseURL: "https://api.experientiallabs.ai/v1", keyEnv: "EXPLABS_API_KEY"},
		{name: "tokenrouter", model: "deepseek/deepseek-v4.1-flash-1017-free", baseURL: "https://api.tokenrouter.com/v1", keyEnv: "TOKENROUTER_API_KEY"},
		{name: "nvidia", model: "nvidia/nemotron-3.5-super-vl-120b-a12b", baseURL: "https://integrate.api.nvidia.com/v1", keyEnv: "NVIDIA_API_KEY"},
		{name: "openrouter", model: "baidu/ernie-5.5-flash-preview:free", baseURL: "https://openrouter.ai/api/v1", keyEnv: "OPENROUTER_API_KEY"},
		{name: "aihubmix", model: "xiaomi-mimo-v2.6-pro-free", baseURL: "https://aihubmix.com/v1", keyEnv: "AIHUBMIX_API_KEY"},
		{name: "infron", model: "moonshotai/kimi-k3.1-pro:free", baseURL: "https://llm.onerouter.pro/v1", keyEnv: "INFRON_API_KEY"},
		{name: "infron", model: "z-ai/glm-5.3:free", baseURL: "https://llm.onerouter.pro/v1", keyEnv: "INFRON_API_KEY"},
		{name: "cheapllm", model: "deepseek-v4.1-flash-1017", baseURL: "https://cheapllm.shop/v1", keyEnv: "CHEAPLLM_API_KEY"},
		{name: "crowllm", model: "nemotron-3-ultra-550b-a55b-uncensored:free", baseURL: "https://crowllm.com/v1", keyEnv: "CROWLLM_API_KEY"},
		{name: "crowllm", model: "crow-roleplay:free", baseURL: "https://crowllm.com/v1", keyEnv: "CROWLLM_API_KEY"},
		{name: "crowllm", model: "laguna-xs-2.1-uncensored:free", baseURL: "https://crowllm.com/v1", keyEnv: "CROWLLM_API_KEY"},
		{name: "nous", model: "deepseek/deepseek-v4.1-flash", baseURL: "https://inference-api.nousresearch.com/v1", keyEnv: "NOUS_API_KEY"},
		{name: "infron", model: "qwen/qwen3.8-27b:free", baseURL: "https://llm.onerouter.pro/v1", keyEnv: "INFRON_API_KEY"},
		{name: "apisfreellm", model: "free-ai", baseURL: "https://api.apisfreellm.com/v1"},
		{name: "sail", model: "deepseek-ai/DeepSeek-V4.1-Flash-1017", baseURL: "https://api.sailresearch.com/v1", keyEnv: "SAIL_API_KEY", paid: true},
		{name: "hiapi", model: "deepseek-v4.1-flash", baseURL: "https://api.hiapi.sh/v1", keyEnv: "HIAPI_API_KEY", paid: true},
	}
}
