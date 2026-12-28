/** Configuration for the MuninnDB client. */
export interface MuninnClientOptions {
  /** Base URL of the MuninnDB server. @default "http://localhost:8476" */
  baseUrl?: string;
  /** Bearer token for authentication. */
  token: string;
  /** Request timeout in milliseconds. @default 30_000 */
  timeout?: number;
  /** Maximum number of retry attempts for transient failures. @default 3 */
  maxRetries?: number;
  /** Base delay in milliseconds for exponential backoff. @default 500 */
  retryBackoff?: number;
  /** Default vault to use when none is specified. @default "default" */
  defaultVault?: string;
}

// ---------------------------------------------------------------------------
// Engram
// ---------------------------------------------------------------------------

interface EngramFields {
  id: string;
  concept: string;
  content: string;
  tags?: string[];
  confidence: number;
  created_at: number;
  embed_dim?: number;
}

export interface Engram extends EngramFields {
  vault?: string;
  stability: number;
  memory_type: number;
  type_label?: string;
  summary?: string;
  entities?: InlineEntity[];
  relationships?: unknown[];
  state: number;
  updated_at: number;
  access_count: number;
  last_access: number;
  deleted_at?: number;
  [key: string]: unknown;
}

export interface EngramItem extends EngramFields {
  vault: string;
}

// ---------------------------------------------------------------------------
// Write
// ---------------------------------------------------------------------------

export interface InlineEntity {
  name: string;
  type: string;
}

export interface InlineRelationship {
  target_id: string;
  relation: string;
  weight?: number;
}

export interface WriteOptions {
  vault?: string;
  concept: string;
  content: string;
  tags?: string[];
  confidence?: number;
  stability?: number;
  memory_type?: number;
  type_label?: string;
  summary?: string;
  entities?: InlineEntity[];
  relationships?: InlineRelationship[];
}

export interface WriteResponse {
  id: string;
  created_at: number;
}

export interface BatchWriteResult {
  index: number;
  id?: string;
  status: string;
  error?: string;
}

export interface BatchWriteResponse {
  results: BatchWriteResult[];
}

// ---------------------------------------------------------------------------
// Activate (semantic recall)
// ---------------------------------------------------------------------------

export interface ActivateOptions {
  vault?: string;
  context: string[];
  threshold?: number;
  max_results?: number;
  max_hops?: number;
  profile?: string;
  mode?: string;
  since?: string;
  before?: string;
  include_why?: boolean;
  brief_mode?: string;
}

export interface ActivationItem {
  id: string;
  concept: string;
  content: string;
  score: number;
  confidence: number;
  tags?: string[];
  memory_type?: number;
  type_label?: string;
  why?: string;
  [key: string]: unknown;
}

export interface BriefSentence {
  engram_id?: string;
  text: string;
  score?: number;
}

export interface ActivateResponse {
  query_id: string;
  total_found: number;
  activations: ActivationItem[];
  latency_ms: number;
  brief?: BriefSentence[];
}

// ---------------------------------------------------------------------------
// Link (association)
// ---------------------------------------------------------------------------

export interface LinkOptions {
  vault?: string;
  source_id: string;
  target_id: string;
  rel_type: number;
  weight?: number;
}

export interface AssociationItem {
  target_id: string;
  rel_type: number;
  weight: number;
  co_activation_count?: number;
  restored_at?: number;
  [key: string]: unknown;
}

// ---------------------------------------------------------------------------
// Evolve
// ---------------------------------------------------------------------------

export interface EvolveResponse {
  id: string;
}

// ---------------------------------------------------------------------------
// Consolidate
// ---------------------------------------------------------------------------

export interface ConsolidateOptions {
  vault?: string;
  ids: string[];
  merged_content: string;
}

export interface ConsolidateResponse {
  id: string;
  archived: string[];
  warnings: string[];
}

// ---------------------------------------------------------------------------
// Decide
// ---------------------------------------------------------------------------

export interface DecideOptions {
  vault?: string;
  decision: string;
  rationale: string;
  alternatives?: string[];
  evidence_ids?: string[];
}

export interface DecideResponse {
  id: string;
}

// ---------------------------------------------------------------------------
// Restore
// ---------------------------------------------------------------------------

export interface RestoreResponse {
  id: string;
  concept: string;
  restored: boolean;
  state: string;
}

// ---------------------------------------------------------------------------
// Traverse
// ---------------------------------------------------------------------------

export interface TraverseOptions {
  vault?: string;
  start_id: string;
  max_hops?: number;
  max_nodes?: number;
  rel_types?: string[];
  follow_entities?: boolean;
}

export interface TraversalNode {
  id: string;
  concept: string;
  hop_dist: number;
  summary?: string;
  [key: string]: unknown;
}

export interface TraversalEdge {
  from_id: string;
  to_id: string;
  rel_type: number;
  weight: number;
  [key: string]: unknown;
}

export interface TraverseResponse {
  nodes: TraversalNode[];
  edges: TraversalEdge[];
  total_reachable: number;
  query_ms: number;
}

// ---------------------------------------------------------------------------
// Explain
// ---------------------------------------------------------------------------

export interface ExplainOptions {
  vault?: string;
  engram_id: string;
  query: string[];
}

export interface ExplainComponents {
  full_text_relevance: number;
  semantic_similarity: number;
  decay_factor: number;
  hebbian_boost: number;
  access_frequency: number;
  confidence: number;
}

export interface ExplainResponse {
  engram_id: string;
  concept: string;
  final_score: number;
  components: ExplainComponents;
  fts_matches: string[];
  assoc_path: string[];
  would_return: boolean;
  threshold: number;
}

// ---------------------------------------------------------------------------
// State management
// ---------------------------------------------------------------------------

export interface SetStateResponse {
  id: string;
  state: string;
  updated: boolean;
  [key: string]: unknown;
}

// ---------------------------------------------------------------------------
// Deleted / soft-delete list
// ---------------------------------------------------------------------------

export interface DeletedEngram {
  id: string;
  concept: string;
  deleted_at: number;
  recoverable_until: number;
  tags?: string[];
}

export interface ListDeletedResponse {
  deleted: DeletedEngram[];
  count: number;
}

// ---------------------------------------------------------------------------
// Retry enrichment
// ---------------------------------------------------------------------------

export interface RetryEnrichResponse {
  engram_id: string;
  plugins_queued: string[];
  already_complete: string[];
  note: string;
}

// ---------------------------------------------------------------------------
// Contradictions
// ---------------------------------------------------------------------------

export interface ContradictionItem {
  id_a: string;
  concept_a: string;
  id_b: string;
  concept_b: string;
  detected_at: number;
}

export interface ContradictionsResponse {
  contradictions: ContradictionItem[];
}

// ---------------------------------------------------------------------------
// Stats
// ---------------------------------------------------------------------------

export interface CoherenceResult {
  score: number;
  orphan_ratio: number;
  contradiction_density: number;
  duplication_pressure: number;
  temporal_variance: number;
  total_engrams: number;
}

export interface StatsResponse {
  engram_count: number;
  vault_count: number;
  storage_bytes: number;
  coherence?: Record<string, CoherenceResult>;
}

// ---------------------------------------------------------------------------
// List engrams
// ---------------------------------------------------------------------------

export interface ListEngramsResponse {
  engrams: EngramItem[];
  total: number;
  limit: number;
  offset: number;
}

// ---------------------------------------------------------------------------
// Session
// ---------------------------------------------------------------------------

export interface SessionEntry {
  id: string;
  concept: string;
  content: string;
  created_at: number;
  [key: string]: unknown;
}

export interface SessionResponse {
  entries: SessionEntry[];
  total: number;
  limit: number;
  offset: number;
}

// ---------------------------------------------------------------------------
// Vaults
// ---------------------------------------------------------------------------

export interface VaultsResponse {
  vaults: string[];
}

// ---------------------------------------------------------------------------
// Guide
// ---------------------------------------------------------------------------

export interface GuideResponse {
  guide: string;
}

// ---------------------------------------------------------------------------
// Health
// ---------------------------------------------------------------------------

export interface HealthResponse {
  status: string;
  version: string;
  uptime_seconds: number;
  db_writable: boolean;
}

// ---------------------------------------------------------------------------
// SSE
// ---------------------------------------------------------------------------

export interface SseEvent {
  event?: string;
  data: Record<string, unknown>;
  id?: string;
  retry?: number;
}
