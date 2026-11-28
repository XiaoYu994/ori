// 与后端领域约束保持一致的业务常量，避免魔法数字散落在表单和 API 模块中。
export const MAX_ORG_NAME_BYTES = 100;
export const MAX_USER_NAME_BYTES = 100;
export const MAX_API_KEY_NAME_BYTES = 100;
export const MAX_LINK_SEARCH_BYTES = 200;
export const MAX_LINK_TITLE_BYTES = 200;
export const MAX_TAG_NAME_BYTES = 50;
export const MAX_TAGS_PER_TENANT = 100;
export const MAX_TAGS_PER_LINK = 10;
export const MAX_TAG_FILTER_IDS = 10;
export const MAX_RETURN_TO_BYTES = 256;
export const MAX_OWNED_ORGS = 10;
export const DEFAULT_ORG_LINK_QUOTA = 1000;
export const DEFAULT_LINKS_PAGE_SIZE = 20;
export const DEFAULT_AUDIT_LOGS_PAGE_SIZE = 20;
export const MAX_WEBHOOKS_PER_TENANT = 5;
export const MAX_WEBHOOK_DESCRIPTION_BYTES = 200;
export const DEFAULT_WEBHOOK_DELIVERIES_PAGE_SIZE = 20;
