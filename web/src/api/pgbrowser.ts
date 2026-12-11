// Database browser & query tool types and API helpers (SPEC section 23).

export interface SchemaOverview {
  schemas: SchemaObjects[];
  extensions: ExtensionInfo[];
}

export interface SchemaObjects {
  name: string;
  tables: TableSummary[];
  views: string[];
  materializedViews: string[];
  functions: FunctionRef[];
  sequences: string[];
  triggers: TriggerRef[];
}

export interface TableSummary {
  name: string;
  estimatedRows: number;
  sizeBytes: number;
}

export interface FunctionRef {
  oid: number;
  name: string;
  kind: "function" | "procedure";
  arguments: string;
  returns: string;
}

export interface TriggerRef {
  name: string;
  table: string;
}

export interface ExtensionInfo {
  name: string;
  version: string;
  schema: string;
  comment: string;
}

export interface TableDetails {
  schema: string;
  name: string;
  columns: ColumnInfo[];
  indexes: IndexInfo[];
  constraints: ConstraintInfo[];
  primaryKey: string[];
  estimatedRows: number;
  sizeBytes: number;
  sql: string;
}

export interface ColumnInfo {
  name: string;
  type: string;
  nullable: boolean;
  default: string | null;
  isPrimaryKey: boolean;
  comment: string;
}

export interface IndexInfo {
  name: string;
  definition: string;
  unique: boolean;
  primary: boolean;
}

export interface ConstraintInfo {
  name: string;
  type: string;
  definition: string;
}

export interface ObjectDef {
  kind: string;
  schema: string;
  name: string;
  definition: string;
}

export interface ResultColumn {
  name: string;
  type: string;
}

export interface ColumnFilter {
  column: string;
  op: "eq" | "neq" | "contains" | "gt" | "lt" | "is_null" | "not_null";
  value: string;
}

export interface TableRowsRequest {
  page?: number;
  pageSize?: number;
  sortCol?: string;
  sortDir?: "asc" | "desc";
  filters?: ColumnFilter[];
}

export interface TableRowsResponse {
  columns: ResultColumn[];
  rows: unknown[][];
  page: number;
  pageSize: number;
  hasMore: boolean;
  totalRows: number | null;
  totalExact: boolean;
  primaryKey: string[];
}

export interface RowEditRequest {
  op: "update" | "insert" | "delete";
  allowChanges?: boolean;
  key?: Record<string, unknown>;
  keys?: Record<string, unknown>[];
  values?: Record<string, unknown>;
}

export interface RowEditPreview {
  sql: string;
}

export interface RowEditResult {
  sql: string;
  rowsAffected: number;
}

export interface DestructiveOp {
  kind: string;
  target: string;
}

export interface QueryRequest {
  sql: string;
  allowChanges?: boolean;
  confirmDestructive?: boolean;
  limit?: number;
  timeoutSec?: number;
}

export interface QueryErrorInfo {
  message: string;
  detail?: string;
  hint?: string;
  position?: number;
  code?: string;
}

export interface StatementResult {
  sql: string;
  columns: ResultColumn[];
  rows: unknown[][];
  rowsAffected: number;
  commandTag: string;
  truncated: boolean;
  durationMs: number;
  error?: QueryErrorInfo;
}

export interface QueryResponse {
  results: StatementResult[];
  durationMs: number;
}

export interface RoleInfo {
  name: string;
  superuser: boolean;
  createDb: boolean;
  createRole: boolean;
  owns: string[];
  memberOf: string[];
}

export interface RolePasswordResult {
  role: string;
  password: string;
}
