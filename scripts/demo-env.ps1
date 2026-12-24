# 在每个 PowerShell 终端运行：. ./scripts/demo-env.ps1
# 点加空格表示“在当前终端加载”，环境变量会被随后启动的 Go 进程继承。
$env:COMPOSE_PROJECT_NAME = 'ai-code-reviewer'
$env:DATABASE_URL = 'postgres://review:review_dev_password@127.0.0.1:5438/ai_code_reviewer?sslmode=disable'
$env:RABBITMQ_URL = 'amqp://review:review_dev_password@127.0.0.1:5676/'
$env:QUEUE_PREFIX = 'ai-code-reviewer.review'
$env:HTTP_ADDR = '127.0.0.1:8091'
$env:WEBHOOK_ADDR = '127.0.0.1:8092'
$env:GITHUB_API_URL = 'http://127.0.0.1:8097'
$env:GITHUB_WEBHOOK_SECRET = 'local-demo-secret-change-before-public'
$env:GITHUB_ALLOWED_REPOS = 'acme/demo'
$env:GITHUB_TOKEN = '' # 本地假 GitHub 不需要令牌。
$env:REVIEW_MODE = 'demo' # 固定样例，无收费模型调用。
$env:AGENT_ENABLED = 'false'
$env:DEMO_DELAY = '3s' # 故意慢三秒，方便看见 running。
$env:TASK_TIMEOUT = '180s'
$env:TASK_LEASE = '210s' # 大于执行预算 + DB 收尾预算 + 余量。
$env:DB_TIMEOUT = '5s'
$env:REDIS_URL = 'redis://127.0.0.1:6382/0'
$env:REDIS_PREFIX = 'ai-code-reviewer.review'
$env:REDIS_TIMEOUT = '300ms'
$env:IDEMPOTENCY_LOCK_TTL = '15s'
$env:LLM_TIMEOUT = '45s'
$env:GITHUB_TIMEOUT = '5s'
# 演示特意使用较小预算，让 examples/token-diff.json 产生两个完整 hunk 分块。
$env:LLM_MAX_OUTPUT_TOKENS = '1024'
$env:TOKEN_CONTEXT_WINDOW = '6000'
$env:TOKEN_SAFETY_MARGIN = '512'
$env:TOKEN_MAX_CHUNKS = '8'
$env:TOKEN_MAX_TOTAL_PROMPT = '100000'
$env:TOKEN_FILTER_ENABLED = 'true'
$env:LLM_PRICE_VERSION = ''
$env:LLM_INPUT_USD_PER_MILLION = ''
$env:LLM_OUTPUT_USD_PER_MILLION = ''
# 开启离线分级路由演示（简单代码 -> demo-cheap-v1，高危/复杂代码 -> demo-flagship-v1；高危问题自动升级复审）
$env:LLM_ROUTING_ENABLED = 'true'
$env:ROUTING_MAX_CHEAP_FILES = '2'
$env:ROUTING_MAX_CHEAP_LINES = '80'
$env:ROUTING_ESCALATE_ON_INVALID = 'true'
$env:ROUTING_ESCALATE_ON_HIGH = 'true'
$env:LLM_CHEAP_MODEL = 'demo-cheap-v1'
$env:LLM_FLAGSHIP_MODEL = 'demo-flagship-v1'
