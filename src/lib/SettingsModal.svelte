<script lang="ts">
  import {
    ALL_OBJECT_TYPES,
    discoverDatabaseScope,
    discoverSchemasForDatabases,
    invoke,
    normalizeDialect,
    type RemoteInfo,
    type TeamConfig,
    type WorkspaceMapping,
  } from "./api";
  import type { DbxConnectionSummary } from "./dbx";

  interface Props {
    open: boolean;
    connections: DbxConnectionSummary[];
    workspace: WorkspaceMapping | null;
    onClose: () => void;
    onSaved: (ws: WorkspaceMapping, cfg: TeamConfig) => void;
    onDeleted?: (workspaceId: string) => void;
    onGitChanged?: () => void;
  }

  let { open, connections, workspace, onClose, onSaved, onDeleted, onGitChanged }: Props = $props();

  // Stable ID per modal session so clicking Discover multiple times never creates duplicate workspaces.
  let draftWorkspaceId = $state("");

  let name = $state("");
  let connectionId = $state("");
  let repoPath = $state("");
  let environment = $state("dev");
  let defaultDatabase = $state("");
  let baseDir = $state("");
  let pollingEnabled = $state(false);
  let pollingSeconds = $state(60);

  // Split team config (.dbsync.json)
  let selectedDatabases = $state<string[]>([]);
  let availableDatabases = $state<string[]>([]);
  let selectedSchemas = $state<string[]>([]);
  let selectedSchemasByDb = $state<Record<string, string[]>>({});
  let availableSchemasByDb = $state<Record<string, string[]>>({});
  let discoveryErrorsByDb = $state<Record<string, string>>({});
  let schemaFilter = $state("");
  let selectedTypes = $state<string[]>([...ALL_OBJECT_TYPES]);
  let excludePatternsText = $state("");
  let stripTablespace = $state(true);
  let stripStorage = $state(true);
  let stripOwner = $state(true);
  let lineEnding = $state<"lf" | "crlf">("lf");
  let blockedBranchesText = $state("main, master, prod, production");

  // Clone & remote helper
  let cloneUrl = $state("");
  let remotes = $state<RemoteInfo[]>([]);
  let remoteName = $state("origin");
  let remoteUrl = $state("");
  let statusMsg = $state("");
  let errMsg = $state("");
  let busy = $state(false);

  const activeDialect = $derived.by<"postgres" | "oracle">(() => {
    const conn = connections.find((c) => c.id === connectionId);
    if (conn) return normalizeDialect(conn.dialect || conn.dbType);
    return workspace?.dialect || "postgres";
  });

  const discoveryTargetDbs = $derived.by(() => {
    if (activeDialect === "postgres" && selectedDatabases.length > 0) return selectedDatabases;
    return [defaultDatabase.trim() || "(default)"];
  });

  function filterSchemaList(list: string[]): string[] {
    const q = schemaFilter.trim().toLowerCase();
    if (!q) return list;
    return list.filter((s) => s.toLowerCase().includes(q));
  }

  function toggleSchemaInDb(db: string, schema: string) {
    const cur = selectedSchemasByDb[db] || [];
    const next = cur.includes(schema) ? cur.filter((s) => s !== schema) : [...cur, schema];
    selectedSchemasByDb = { ...selectedSchemasByDb, [db]: next };
  }

  $effect(() => {
    if (!open) return;
    errMsg = "";
    statusMsg = "";
    if (workspace) {
      draftWorkspaceId = workspace.id;
      name = workspace.name;
      connectionId = workspace.connectionId;
      repoPath = workspace.repoPath;
      environment = workspace.environment || "dev";
      defaultDatabase = workspace.defaultDatabase || "";
      pollingEnabled = workspace.pollingEnabled;
      pollingSeconds = workspace.pollingSeconds || 60;
      remotes = [];
      remoteName = "origin";
      remoteUrl = "";
      loadRepoConfig(workspace.repoPath, workspace.dialect);
    } else {
      draftWorkspaceId = `ws-${Date.now()}`;
      const first = connections[0];
      name = first ? `${first.name} Git Sync` : "DB Git Sync";
      connectionId = first?.id || "";
      defaultDatabase = first?.database || "";
      repoPath = "";
      environment = "dev";
      baseDir = "";
      pollingEnabled = false;
      pollingSeconds = 60;
      remotes = [];
      remoteName = "origin";
      remoteUrl = "";
      selectedDatabases = [];
      selectedSchemas = [];
      selectedSchemasByDb = {};
      availableSchemasByDb = {};
      discoveryErrorsByDb = {};
      selectedTypes = [...ALL_OBJECT_TYPES];
      excludePatternsText = "";
      stripTablespace = true;
      stripStorage = true;
      stripOwner = true;
      lineEnding = "lf";
      blockedBranchesText = "main, master, prod, production";
    }
  });

  function cleanPath(p: string): string {
    let s = p.trim();
    while (
      s.length >= 2 &&
      ((s.startsWith('"') && s.endsWith('"')) || (s.startsWith("'") && s.endsWith("'")))
    ) {
      s = s.slice(1, -1).trim();
    }
    return s;
  }

  async function loadRepoConfig(path: string, dialect: string) {
    const cleaned = cleanPath(path);
    if (!cleaned) return;
    try {
      const res = await invoke<{ config: TeamConfig; exists: boolean }>("dbsync/config/get", {
        repoPath: cleaned,
        dialect,
      });
      const cfg = res.config;
      baseDir = cfg.baseDir || "";
      selectedDatabases = cfg.databases || [];
      selectedSchemas = cfg.schemas?.include || [];
      selectedSchemasByDb = cfg.databaseSchemas ? { ...cfg.databaseSchemas } : {};
      selectedTypes = cfg.objects?.types?.length ? cfg.objects.types : [...ALL_OBJECT_TYPES];
      excludePatternsText = (cfg.objects?.excludePatterns || []).join(", ");
      stripTablespace = cfg.normalization?.stripTablespace ?? true;
      stripStorage = cfg.normalization?.stripStorage ?? true;
      stripOwner = cfg.normalization?.stripOwner ?? true;
      lineEnding = cfg.normalization?.lineEnding === "crlf" ? "crlf" : "lf";
      const guard = cfg.branchGuards?.[environment];
      blockedBranchesText = (guard?.blockedBranches || []).join(", ");
      await loadRemotes(cleaned);
    } catch (e) {
      errMsg = String(e);
    }
  }

  async function loadRemotes(path: string) {
    const cleaned = cleanPath(path);
    if (!cleaned) {
      remotes = [];
      return;
    }
    try {
      const res = await invoke<{ remotes: RemoteInfo[] }>("dbsync/git/remotes", {
        repoPath: cleaned,
      });
      remotes = res.remotes || [];
      const origin = remotes.find((r) => r.name === "origin") || remotes[0];
      if (origin && !remoteUrl.trim()) {
        remoteName = origin.name;
        remoteUrl = origin.fetchUrl;
      }
    } catch {
      remotes = [];
    }
  }

  async function handleSaveRemote() {
    errMsg = "";
    statusMsg = "";
    const target = cleanPath(repoPath);
    if (!target) {
      errMsg = "Enter a local Git repo path first.";
      return;
    }
    if (!remoteUrl.trim()) {
      errMsg = "Enter a remote URL (SSH or HTTPS).";
      return;
    }
    const name = remoteName.trim() || "origin";
    repoPath = target;
    busy = true;
    try {
      const res = await invoke<{ remotes: RemoteInfo[] }>("dbsync/git/remote/set", {
        repoPath: target,
        name,
        url: remoteUrl.trim(),
      });
      remotes = res.remotes || [];
      remoteName = name;
      statusMsg = `Saved remote "${name}" → ${remoteUrl.trim()}`;
      onGitChanged?.();
    } catch (e) {
      errMsg = String(e);
    } finally {
      busy = false;
    }
  }

  async function handleRemoveRemote(name: string) {
    errMsg = "";
    statusMsg = "";
    const target = cleanPath(repoPath);
    if (!target) return;
    busy = true;
    try {
      const res = await invoke<{ remotes: RemoteInfo[] }>("dbsync/git/remote/remove", {
        repoPath: target,
        name,
      });
      remotes = res.remotes || [];
      if (remoteName === name) {
        remoteName = "origin";
        remoteUrl = "";
      }
      statusMsg = `Removed remote "${name}"`;
      onGitChanged?.();
    } catch (e) {
      errMsg = String(e);
    } finally {
      busy = false;
    }
  }

  async function handleGitInit() {
    errMsg = "";
    statusMsg = "";
    const target = cleanPath(repoPath);
    if (!target) {
      errMsg = "Enter a local repo folder path first.";
      return;
    }
    repoPath = target;
    busy = true;
    try {
      await invoke("dbsync/git/init", { repoPath: target });
      statusMsg = `Initialized Git repository at ${target}`;
      await loadRemotes(target);
      onGitChanged?.();
    } catch (e) {
      errMsg = String(e);
    } finally {
      busy = false;
    }
  }

  async function handleGitClone() {
    errMsg = "";
    statusMsg = "";
    const target = cleanPath(repoPath);
    if (!cloneUrl.trim() || !target) {
      errMsg = "Enter both Clone URL and target local folder path.";
      return;
    }
    repoPath = target;
    busy = true;
    try {
      await invoke("dbsync/git/clone", {
        remoteUrl: cloneUrl.trim(),
        targetDir: target,
      });
      statusMsg = `Cloned ${cloneUrl.trim()} → ${target}`;
      await loadRepoConfig(target, activeDialect);
      onGitChanged?.();
    } catch (e) {
      errMsg = String(e);
    } finally {
      busy = false;
    }
  }

  async function handleDiscover() {
    errMsg = "";
    statusMsg = "";
    if (!connectionId) {
      errMsg = "Select a DBX connection first.";
      return;
    }
    const target = cleanPath(repoPath);
    repoPath = target;
    busy = true;
    try {
      const tempWs: WorkspaceMapping = {
        id: draftWorkspaceId || `ws-${Date.now()}`,
        name: name || "DB Git Sync",
        connectionId,
        dialect: activeDialect,
        repoPath: target || ".",
        environment,
        defaultDatabase: defaultDatabase.trim() || undefined,
        pollingEnabled,
        pollingSeconds,
        useDirectConn: false,
      };
      // Ensure workspace exists for discovery planner if new.
      if (target) {
        await invoke("dbsync/workspaces/save", { ...tempWs });
      }
      const scope = await discoverDatabaseScope(tempWs, defaultDatabase.trim() || undefined);
      availableDatabases = scope.databases;
      if (availableDatabases.length > 0 && selectedDatabases.length === 0 && defaultDatabase.trim()) {
        const match = availableDatabases.find((d) => d.toLowerCase() === defaultDatabase.trim().toLowerCase());
        if (match) selectedDatabases = [match];
      }

      // Discover schemas across ALL checked databases (so e.g. both mcgdata & oti load independently).
      const targetDbs =
        activeDialect === "postgres" && selectedDatabases.length > 0
          ? selectedDatabases
          : [defaultDatabase.trim() || ""];

      const perDb = await discoverSchemasForDatabases(tempWs, targetDbs);
      const nextAvail: Record<string, string[]> = {};
      const nextErrs: Record<string, string> = {};
      let totalSchemas = 0;
      for (const db of targetDbs) {
        const key = db || "(default)";
        nextAvail[key] = perDb.schemasByDb[db] || [];
        totalSchemas += nextAvail[key].length;
        if (perDb.errorsByDb[db]) nextErrs[key] = perDb.errorsByDb[db];
      }
      availableSchemasByDb = nextAvail;
      discoveryErrorsByDb = nextErrs;
      const errCount = Object.keys(nextErrs).length;
      statusMsg = `Discovered ${totalSchemas} schema(s) across ${targetDbs.length} database(s)${errCount ? ` (${errCount} DB error)` : ""}.`;
    } catch (e) {
      errMsg = String(e);
    } finally {
      busy = false;
    }
  }

  function toggleValue(list: string[], value: string): string[] {
    return list.includes(value) ? list.filter((v) => v !== value) : [...list, value];
  }

  async function handleSave() {
    errMsg = "";
    const target = cleanPath(repoPath);
    if (!connectionId || !target) {
      errMsg = "Connection and local Git repo path are required.";
      return;
    }
    repoPath = target;
    busy = true;
    try {
      const ws: WorkspaceMapping = {
        id: draftWorkspaceId || workspace?.id || `ws-${Date.now()}`,
        name: name.trim() || "DB Git Sync",
        connectionId,
        dialect: activeDialect,
        repoPath: target,
        environment: environment.trim() || "dev",
        defaultDatabase: defaultDatabase.trim() || undefined,
        pollingEnabled,
        pollingSeconds: Math.max(15, Number(pollingSeconds) || 60),
        useDirectConn: false,
      };
      const existing = await invoke<{ config: TeamConfig }>("dbsync/config/get", {
        repoPath: ws.repoPath,
        dialect: ws.dialect,
      });
      const guards = { ...(existing.config.branchGuards || {}) };
      const blocked = blockedBranchesText
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean);
      if (blocked.length > 0) {
        guards[ws.environment.toLowerCase()] = { blockedBranches: blocked };
      } else {
        delete guards[ws.environment.toLowerCase()];
      }
      const cleanedDbSchemas: Record<string, string[]> = {};
      for (const [k, v] of Object.entries(selectedSchemasByDb)) {
        if (k !== "(default)" && v.length > 0) {
          cleanedDbSchemas[k] = v;
        }
      }
      const cfg: TeamConfig = {
        ...existing.config,
        version: 1,
        dialect: ws.dialect,
        baseDir: baseDir.trim() || undefined,
        databases: selectedDatabases,
        databaseSchemas: Object.keys(cleanedDbSchemas).length > 0 ? cleanedDbSchemas : undefined,
        schemas: {
          ...existing.config.schemas,
          include: selectedSchemasByDb["(default)"]?.length ? selectedSchemasByDb["(default)"] : selectedSchemas,
        },
        objects: {
          ...existing.config.objects,
          types: selectedTypes,
          excludePatterns: excludePatternsText
            .split(",")
            .map((s) => s.trim())
            .filter(Boolean),
        },
        normalization: {
          stripTablespace,
          stripStorage,
          stripOwner,
          lineEnding,
        },
        branchGuards: guards,
      };

      await invoke("dbsync/workspaces/save", { ...ws });
      await invoke("dbsync/config/save", { repoPath: ws.repoPath, config: cfg });
      onSaved(ws, cfg);
      onClose();
    } catch (e) {
      errMsg = String(e);
    } finally {
      busy = false;
    }
  }
</script>

{#if open}
  <div class="backdrop" role="presentation">
    <div class="modal dbx-card" role="dialog" aria-modal="true" aria-label="Workspace Settings">
      <header class="modal-header">
        <h2>{workspace ? "Workspace Settings" : "New DB Git Sync Workspace"}</h2>
        <button class="dbx-btn dbx-btn--ghost" type="button" onclick={onClose}>✕</button>
      </header>

      <div class="modal-body">
        {#if errMsg}
          <div class="banner err">{errMsg}</div>
        {/if}
        {#if statusMsg}
          <div class="banner ok">{statusMsg}</div>
        {/if}

        <div class="section">
          <div class="dbx-section-title">Connection & Repository</div>
          <div class="grid2">
            <label class="field">
              <span class="dbx-label">Workspace Name</span>
              <input class="dbx-input" bind:value={name} placeholder="Core PG Dev" />
            </label>
            <label class="field">
              <span class="dbx-label">DBX Connection ({activeDialect})</span>
              <select class="dbx-select" bind:value={connectionId}>
                {#each connections as conn (conn.id)}
                  <option value={conn.id}>
                    {conn.name} ({conn.dialect || conn.dbType || "?"})
                  </option>
                {/each}
              </select>
            </label>
          </div>

          <label class="field">
            <span class="dbx-label">Local Git Repo Path</span>
            <div class="inline">
              <input class="dbx-input" bind:value={repoPath} placeholder="D:/repos/my-db-schema" />
              <button class="dbx-btn" type="button" disabled={busy} onclick={handleGitInit}>
                git init
              </button>
            </div>
          </label>

          <label class="field">
            <span class="dbx-label">Clone Remote (optional, uses OS SSH / Git Credential Manager)</span>
            <div class="inline">
              <input
                class="dbx-input"
                bind:value={cloneUrl}
                placeholder="https://github.com/org/db-schema.git"
              />
              <button class="dbx-btn" type="button" disabled={busy} onclick={handleGitClone}>
                git clone
              </button>
            </div>
          </label>

          <div class="field">
            <span class="dbx-label">Manage Git Remote (add / update URL)</span>
            <div class="inline">
              <input
                class="dbx-input remote-name-input"
                bind:value={remoteName}
                placeholder="origin"
              />
              <input
                class="dbx-input"
                bind:value={remoteUrl}
                placeholder="git@host:org/repo.git or https://host/org/repo.git"
              />
              <button class="dbx-btn" type="button" disabled={busy} onclick={handleSaveRemote}>
                Save Remote
              </button>
            </div>
            {#if remotes.length > 0}
              <div class="remote-list">
                {#each remotes as r (r.name)}
                  <div class="remote-item">
                    <button
                      type="button"
                      class="remote-pick"
                      onclick={() => {
                        remoteName = r.name;
                        remoteUrl = r.fetchUrl;
                      }}
                      title="Click to edit"
                    >
                      <strong>{r.name}</strong>
                      <span class="remote-url">{r.fetchUrl}</span>
                    </button>
                    <button
                      type="button"
                      class="dbx-btn dbx-btn--ghost remote-del"
                      disabled={busy}
                      onclick={() => handleRemoveRemote(r.name)}
                      title="Remove remote"
                    >
                      Remove
                    </button>
                  </div>
                {/each}
              </div>
            {/if}
          </div>

          <div class="grid3">
            <label class="field">
              <span class="dbx-label">Subfolder (baseDir)</span>
              <input class="dbx-input" bind:value={baseDir} placeholder="database (optional)" />
            </label>
            <label class="field">
              <span class="dbx-label">Environment Tag</span>
              <select class="dbx-select" bind:value={environment}>
                <option value="dev">dev</option>
                <option value="staging">staging</option>
                <option value="prod">prod</option>
              </select>
            </label>
            <label class="field">
              <span class="dbx-label">Default Database (PG)</span>
              <input class="dbx-input" bind:value={defaultDatabase} placeholder="postgres" />
            </label>
          </div>
        </div>

        <div class="section">
          <div class="section-head">
            <span class="dbx-section-title">Scope Filter (4-Level)</span>
            <button class="dbx-btn" type="button" disabled={busy} onclick={handleDiscover}>
              Discover DBs & Schemas
            </button>
          </div>

          {#if activeDialect === "postgres" && availableDatabases.length > 0}
            <div class="field">
              <span class="dbx-label">Databases (empty = default DB only)</span>
              <div class="chips">
                {#each availableDatabases as db}
                  <label class="chip">
                    <input
                      type="checkbox"
                      checked={selectedDatabases.includes(db)}
                      onchange={() => (selectedDatabases = toggleValue(selectedDatabases, db))}
                    />
                    {db}
                  </label>
                {/each}
              </div>
            </div>
          {/if}

          <div class="field">
            <div class="inline-between">
              <span class="dbx-label">
                Schemas Include Whitelist (per database · empty = all non-system schemas)
              </span>
              {#if Object.keys(availableSchemasByDb).length > 0}
                <input
                  class="dbx-input mini"
                  placeholder="Filter schemas…"
                  bind:value={schemaFilter}
                />
              {/if}
            </div>
            {#if activeDialect === "postgres" && selectedDatabases.length > 1}
              <div class="multi-hint">
                Multi-DB aktif → file disimpan terpisah per DB: <code>&lt;database&gt;/&lt;schema&gt;/&lt;type&gt;/&lt;name&gt;.sql</code> (schema dengan nama sama antar DB tidak akan tabrakan).
              </div>
            {/if}
            {#if Object.keys(availableSchemasByDb).length > 0}
              <div class="per-db-groups">
                {#each discoveryTargetDbs as dbKey (dbKey)}
                  <div class="db-group">
                    <div class="db-group-head">
                      <strong>{dbKey}</strong>
                      <span class="db-group-meta">
                        {(selectedSchemasByDb[dbKey] || []).length} selected
                      </span>
                    </div>
                    {#if discoveryErrorsByDb[dbKey]}
                      <div class="banner err">
                        {discoveryErrorsByDb[dbKey]}
                      </div>
                    {:else if !availableSchemasByDb[dbKey]}
                      <div class="db-group-meta">
                        Click "Discover DBs &amp; Schemas" to load schemas for {dbKey}.
                      </div>
                    {:else}
                      <div class="chips scroll">
                        {#each filterSchemaList(availableSchemasByDb[dbKey]) as sc}
                          <label class="chip">
                            <input
                              type="checkbox"
                              checked={(selectedSchemasByDb[dbKey] || []).includes(sc)}
                              onchange={() => toggleSchemaInDb(dbKey, sc)}
                            />
                            {sc}
                          </label>
                        {/each}
                      </div>
                    {/if}
                  </div>
                {/each}
              </div>
            {:else}
              <input
                class="dbx-input"
                placeholder="Comma-separated schemas, e.g. public, billing (or click Discover)"
                value={selectedSchemas.join(", ")}
                oninput={(e) =>
                  (selectedSchemas = e.currentTarget.value
                    .split(",")
                    .map((s) => s.trim())
                    .filter(Boolean))}
              />
            {/if}
          </div>

          <div class="field">
            <span class="dbx-label">Object Types</span>
            <div class="chips">
              {#each ALL_OBJECT_TYPES as t}
                <label class="chip">
                  <input
                    type="checkbox"
                    checked={selectedTypes.includes(t)}
                    onchange={() => (selectedTypes = toggleValue(selectedTypes, t))}
                  />
                  {t}
                </label>
              {/each}
            </div>
          </div>

          <label class="field">
            <span class="dbx-label">Exclude Name Patterns (comma-separated globs)</span>
            <input
              class="dbx-input"
              bind:value={excludePatternsText}
              placeholder="tmp_*, *_backup"
            />
          </label>
        </div>

        <div class="section">
          <div class="dbx-section-title">Normalization, Polling & Branch-Env Guard</div>
          <div class="chips">
            <label class="chip">
              <input type="checkbox" bind:checked={stripTablespace} /> Strip TABLESPACE
            </label>
            <label class="chip">
              <input type="checkbox" bind:checked={stripStorage} /> Strip STORAGE / PCTFREE
            </label>
            <label class="chip">
              <input type="checkbox" bind:checked={stripOwner} /> Strip OWNER TO
            </label>
            <label class="chip">
              <input type="checkbox" bind:checked={pollingEnabled} /> Background polling (sec):
            </label>
            <input
              class="dbx-input mini"
              type="number"
              min="15"
              bind:value={pollingSeconds}
              disabled={!pollingEnabled}
            />
          </div>
          <label class="field">
            <span class="dbx-label">Blocked branches for "{environment}" env (Branch-Env Guard)</span>
            <input
              class="dbx-input"
              bind:value={blockedBranchesText}
              placeholder="main, master, prod"
            />
          </label>
        </div>
      </div>

      <footer class="modal-footer">
        {#if workspace && onDeleted}
          <button
            class="dbx-btn dbx-btn--danger"
            type="button"
            disabled={busy}
            style="margin-right:auto"
            onclick={async () => {
              busy = true;
              try {
                await invoke("dbsync/workspaces/delete", { workspaceId: workspace!.id });
                onDeleted(workspace!.id);
                onClose();
              } catch (e) {
                errMsg = String(e);
              } finally {
                busy = false;
              }
            }}
          >
            Delete Workspace
          </button>
        {/if}
        <button class="dbx-btn dbx-btn--ghost" type="button" onclick={onClose}>Cancel</button>
        <button class="dbx-btn dbx-btn--primary" type="button" disabled={busy} onclick={handleSave}>
          Save Workspace & .dbsync.json
        </button>
      </footer>
    </div>
  </div>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.48);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 85;
    padding: 16px;
  }
  .modal {
    width: min(760px, 96vw);
    max-height: 90vh;
    display: flex;
    flex-direction: column;
    padding: 0;
    border-radius: 10px;
    overflow: hidden;
    background: var(--color-background, #18181b);
    box-shadow: 0 24px 64px rgba(0, 0, 0, 0.45);
  }
  .modal-header,
  .modal-footer {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 12px 16px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 12%, transparent);
  }
  .modal-footer {
    border-bottom: 0;
    border-top: 1px solid color-mix(in srgb, currentColor 12%, transparent);
    justify-content: flex-end;
    gap: 8px;
  }
  h2 {
    margin: 0;
    font-size: 15px;
  }
  .modal-body {
    padding: 14px 16px;
    overflow: auto;
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .section {
    display: flex;
    flex-direction: column;
    gap: 10px;
  }
  .section-head,
  .inline-between {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }
  .grid2 {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 10px;
  }
  .grid3 {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 10px;
  }
  .field {
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .inline {
    display: flex;
    gap: 6px;
  }
  .inline .dbx-input {
    flex: 1;
  }
  .inline .remote-name-input {
    flex: 0 0 110px;
  }
  .remote-list {
    display: flex;
    flex-direction: column;
    gap: 4px;
    margin-top: 4px;
  }
  .remote-item {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 8px;
    border-radius: 6px;
    background: color-mix(in srgb, currentColor 6%, transparent);
    font-size: 12px;
  }
  .remote-pick {
    flex: 1;
    min-width: 0;
    display: flex;
    align-items: center;
    gap: 8px;
    border: 0;
    background: transparent;
    color: inherit;
    text-align: left;
    cursor: pointer;
    padding: 0;
  }
  .remote-url {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    opacity: 0.78;
    font-family: ui-monospace, monospace;
    font-size: 11px;
  }
  .remote-del {
    padding: 2px 8px;
    font-size: 11px;
  }
  .mini {
    width: 140px;
    padding: 4px 8px;
    font-size: 12px;
  }
  .chips {
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
  }
  .chips.scroll {
    max-height: 110px;
    overflow: auto;
    padding: 6px;
    border-radius: 6px;
    border: 1px solid color-mix(in srgb, currentColor 12%, transparent);
  }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 12px;
    padding: 3px 8px;
    border-radius: 5px;
    background: color-mix(in srgb, currentColor 7%, transparent);
    cursor: pointer;
  }
  .banner {
    padding: 8px 10px;
    border-radius: 6px;
    font-size: 12px;
  }
  .banner.err {
    background: rgba(220, 38, 38, 0.14);
    color: #ef4444;
  }
  .banner.ok {
    background: rgba(22, 163, 74, 0.14);
    color: #22c55e;
  }
  .multi-hint {
    font-size: 11px;
    padding: 6px 8px;
    border-radius: 6px;
    background: color-mix(in srgb, #3b82f6 12%, transparent);
    color: #60a5fa;
  }
  .per-db-groups {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .db-group {
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 6px 8px;
    border-radius: 6px;
    border: 1px solid color-mix(in srgb, currentColor 12%, transparent);
  }
  .db-group-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    font-size: 12px;
  }
  .db-group-meta {
    font-size: 11px;
    opacity: 0.65;
  }
</style>
