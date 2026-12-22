export interface DbxTheme {
  appearance: "light" | "dark";
  tokens: Record<string, string>;
}

export interface DbxCapabilities {
  downloadFile?: boolean;
  planApi?: boolean;
  schemaMetadataApi?: boolean;
  dataApi?: boolean;
  connectionsApi?: boolean;
  connectionEditApi?: boolean;
  storage?: boolean;
  ai?: boolean;
  aiModelDiscovery?: boolean;
  aiCompletion?: boolean;
  aiRecommendations?: boolean;
  observations?: boolean;
  clipboardRead?: boolean;
  clipboardWrite?: boolean;
  clipboardImageWrite?: boolean;
}

export interface DbxConnectionSummary {
  id: string;
  name: string;
  dialect?: string;
  dbType?: string;
  connected?: boolean;
  isConnected?: boolean;
  readOnly?: boolean;
  database?: string;
  schema?: string;
}

export interface DbxQueryColumn {
  name: string;
  dataType?: string;
}

export interface DbxQueryResult {
  dbType: string;
  columns: DbxQueryColumn[];
  rows: unknown[][];
  truncated: boolean;
  elapsedMs: number;
}

export interface DbxHostObservationEvent {
  id: number;
  tsMs: number;
  kind: string;
  connectionId?: string;
  database?: string;
  payload: Record<string, unknown>;
}

export interface DbxAiModel {
  configId: string;
  name: string;
  model: string;
  isDefault: boolean;
}

export interface DbxPluginAPI {
  ready: Promise<Record<string, unknown>>;
  context: Record<string, unknown>;
  locale: string;
  theme?: DbxTheme;
  capabilities: DbxCapabilities;
  onContext(listener: (ctx: Record<string, unknown>) => void): () => void;
  invoke<T = unknown>(method: string, params?: Record<string, unknown>, options?: { timeoutMs?: number }): Promise<T>;
  notify(method: string, params?: Record<string, unknown>): void;
  request?<T = unknown>(method: string, params?: Record<string, unknown>): Promise<T>;
  setTitle?(title: string | null): Promise<void>;
  getTitle?(): Promise<string | null>;
  getConnections?(): Promise<DbxConnectionSummary[]>;
  connections?: {
    list(): Promise<DbxConnectionSummary[]>;
  };
  queryData?(params: {
    connectionId: string;
    database?: string;
    schema?: string;
    sql: string;
    maxRows?: number;
    timeoutMs?: number;
  }): Promise<DbxQueryResult>;
  getTableMetadata?(params: {
    connectionId: string;
    database?: string;
    schema?: string;
    table: string;
  }): Promise<{
    columns: Array<{
      name: string;
      dataType: string;
      nullable: boolean;
      length?: number | null;
      precision?: number | null;
      scale?: number | null;
      default?: string | null;
    }>;
  }>;
  storage?: {
    get<T = unknown>(key: string): Promise<T | null>;
    set(key: string, value: unknown): Promise<void>;
    delete(key: string): Promise<void>;
  };
  ai?: {
    listModels(): Promise<DbxAiModel[]>;
    generateText(params: { configId: string; model: string; prompt: string }): Promise<{ text: string }>;
    openConversation(params: {
      title: string;
      prompt: string;
      context?: unknown;
      send?: boolean;
      mode?: "ask" | "agent";
    }): Promise<void>;
  };
  onEvent?(listener: (event: { method: string; params: unknown }) => void): () => void;
  onHostEvent?(listener: (event: DbxHostObservationEvent) => void): () => void;
  onHostGap?(listener: (notice: { skipped: number }) => void): () => void;
}

declare global {
  interface Window {
    dbxPlugin: DbxPluginAPI;
  }
}

export {};
