# 在项目根目录执行 . ./scripts/test-env.ps1；仅设置集成测试环境变量，不清理数据。
# 首次初始化 PostgreSQL 数据卷时，Compose 会自动创建专用测试库。
$env:COMPOSE_PROJECT_NAME = 'ai-code-reviewer'
$env:TEST_DATABASE_URL = 'postgres://review:review_dev_password@127.0.0.1:5438/ai_code_reviewer_test?sslmode=disable'
$env:TEST_RABBITMQ_URL = 'amqp://review:review_dev_password@127.0.0.1:5676/'
$env:TEST_REDIS_URL = 'redis://127.0.0.1:6382/0'
