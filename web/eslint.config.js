import js from '@eslint/js';
import globals from 'globals';
import reactHooks from 'eslint-plugin-react-hooks';
import reactRefresh from 'eslint-plugin-react-refresh';
import tseslint from 'typescript-eslint';

const FEATURE_DOMAINS = [
  'auth',
  'orgs',
  'overview',
  'links',
  'domains',
  'members',
  'api-keys',
  'webhooks',
  'audit',
  'account',
];

function buildFeatureImportRestrictions(domain) {
  const patterns = [
    {
      regex: '^(@/app/|(\\.\\./)+app/)(router|AuthGuard|ConsoleLayout)(/|$)',
      message: '业务领域禁止反向依赖 app 壳层实现（仅允许使用 routes 或 org-context）。',
    },
  ];

  for (const other of FEATURE_DOMAINS) {
    if (other === domain || other === 'auth') continue;
    if (domain === 'api-keys' && other === 'members') {
      patterns.push({
        regex: '^(@/features/|(\\.\\./)+(?:features/)?)members(?!/api$)(/.*)?$',
        message: 'api-keys 仅允许只读复用 members/api，禁止引入 members 其他模块。',
      });
      continue;
    }
    if (domain === 'links' && other === 'audit') {
      patterns.push({
        regex:
          '^(@/features/|(\\.\\./)+(?:features/)?)audit(?!/api$|/audit-display$|/AuditTimeline$)(/.*)?$',
        message:
          'links 仅允许只读复用 audit/{api,audit-display,AuditTimeline}，禁止引入 audit 其他模块。',
      });
      continue;
    }
    if (domain === 'links' && other === 'domains') {
      patterns.push({
        regex: '^(@/features/|(\\.\\./)+(?:features/)?)domains(?!/api$)(/.*)?$',
        message: 'links 仅允许只读复用 domains/api，禁止引入 domains 其他模块。',
      });
      continue;
    }
    patterns.push({
      regex: `^(@/features/|(\\.\\./)+(?:features/)?)${other}(/|$)`,
      message: `features/${domain} 禁止跨领域依赖 features/${other}（仅允许复用 features/auth）。`,
    });
  }
  return patterns;
}

export default tseslint.config(
  { ignores: ['dist', 'node_modules', 'src/lib/openapi.generated.ts'] },
  {
    extends: [js.configs.recommended, ...tseslint.configs.recommended],
    files: ['**/*.{ts,tsx}'],
    languageOptions: {
      ecmaVersion: 2022,
      globals: globals.browser,
    },
    plugins: {
      'react-hooks': reactHooks,
      'react-refresh': reactRefresh,
    },
    rules: {
      ...reactHooks.configs.recommended.rules,
      'react-refresh/only-export-components': ['warn', { allowConstantExport: true }],
      '@typescript-eslint/no-unused-vars': [
        'error',
        { argsIgnorePattern: '^_', varsIgnorePattern: '^_' },
      ],
    },
  },
  {
    files: ['src/**/*.{ts,tsx}'],
    languageOptions: {
      parserOptions: {
        projectService: true,
        tsconfigRootDir: import.meta.dirname,
      },
    },
    rules: {
      '@typescript-eslint/no-floating-promises': 'error',
      '@typescript-eslint/no-misused-promises': [
        'error',
        { checksVoidReturn: { attributes: false } },
      ],
      '@typescript-eslint/switch-exhaustiveness-check': 'error',
    },
  },
  {
    files: ['src/lib/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': [
        'error',
        {
          patterns: [
            {
              regex: '^(@/|(\\.\\./)+)(components|features|app)(/|$)',
              message: 'src/lib 必须保持零业务与零 UI 耦合，禁止依赖 components/features/app。',
            },
          ],
        },
      ],
    },
  },
  {
    files: ['src/components/**/*.{ts,tsx}'],
    rules: {
      'no-restricted-imports': [
        'error',
        {
          patterns: [
            {
              regex: '^(@/|(\\.\\./)+)(features|app)(/|$)',
              message: 'src/components 必须保持零业务耦合，禁止依赖 features/app。',
            },
          ],
        },
      ],
    },
  },
  ...FEATURE_DOMAINS.map((domain) => ({
    files: [`src/features/${domain}/**/*.{ts,tsx}`],
    rules: {
      'no-restricted-imports': [
        'error',
        {
          patterns: buildFeatureImportRestrictions(domain),
        },
      ],
    },
  })),
  {
    files: ['src/**/*.{ts,tsx}'],
    ignores: ['src/**/*.test.{ts,tsx}', 'src/test/**'],
    rules: {
      'max-lines': ['error', { max: 900, skipBlankLines: true, skipComments: true }],
      'max-lines-per-function': [
        'error',
        { max: 650, skipBlankLines: true, skipComments: true, IIFEs: true },
      ],
    },
  },
);
