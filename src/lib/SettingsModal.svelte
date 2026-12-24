<script lang="ts">
  import Icon from "./Icon.svelte";
  import {
    ALL_OBJECT_TYPES,
    discoverDatabaseScope,
    discoverSchemasForDatabases,
    invoke,
    normalizeDialect,
    type LockfileSummary,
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

  let activeTab = $state<"repo" | "scope" | "sync">("repo");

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
  let lockfileEnabled = $state(true);
  let lockSummary = $state<LockfileSummary | null>(null);
  let repoConfigExists = $state(false);
  let loadedConfigPath = "";
  let loadedTeamConfig: TeamConfig | null = null;
  let initialTeamSnapshot = "";
  let blockedBranchesDirty = false;

  function sortUnique(list: string[]): string[] {
    return Array.from(new Set(list.map((s) => s.trim()).filter(Boolean))).sort();
  }

  function buildTeamSnapshot(parts: {
    dialect: string;
    baseDir: string;
    databases: string[];
    databaseSchemas: Record<string, string[]>;
    schemasInclude: string[];
    types: string[];
    excludePatterns: string[];
    stripTablespace: boolean;
    stripStorage: boolean;
    stripOwner: boolean;
    lineEnding: string;
    lockfileEnabled: boolean;
  }): string {
    const dbSchemasNorm: Record<string, string[]> = {};
    for (const k of Object.keys(parts.databaseSchemas).sort()) {
      if (k === "(default)") continue;
      const vals = sortUnique(parts.databaseSchemas[k] || []);
      if (vals.length > 0) dbSchemasNorm[k] = vals;
    }
    return JSON.stringify({
      dialect: parts.dialect,
      baseDir: parts.baseDir.trim(),
      databases: sortUnique(parts.databases),
      databaseSchemas: dbSchemasNorm,
      schemasInclude: sortUnique(parts.schemasInclude),
      types: sortUnique(parts.types),
      excludePatterns: sortUnique(parts.excludePatterns),
      stripTablespace: parts.stripTablespace,
      stripStorage: parts.stripStorage,
      stripOwner: parts.stripOwner,
      lineEnding: parts.lineEnding,
      lockfileEnabled: parts.lockfileEnabled,
    });
  }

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
    activeTab = "repo";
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
      lockfileEnabled = true;
      lockSummary = null;
      repoConfigExists = false;
      loadedConfigPath = "";
      loadedTeamConfig = null;
      initialTeamSnapshot = "";
      blockedBranchesDirty = false;
      void loadRepoConfig(workspace.repoPath, workspace.dialect, false);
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
      lockfileEnabled = true;
      lockSummary = null;
      repoConfigExists = false;
      loadedConfigPath = "";
      loadedTeamConfig = null;
      initialTeamSnapshot = "";
      blockedBranchesDirty = false;
    }
  });

  $effect(() => {
    if (!open) return;
    function onKey(e: KeyboardEvent) {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      }
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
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

  async function loadRepoConfig(path: string, dialect: string, announce = false) {
    const cleaned = cleanPath(path);
    if (!cleaned) return;
    try {
      const res = await invoke<{
        config: TeamConfig;
        exists: boolean;
        lockSummary?: LockfileSummary;
      }>("dbsync/config/get", {
        repoPath: cleaned,
        dialect,
      });
      const cfg = res.config;
      loadedConfigPath = cleaned;
      loadedTeamConfig = cfg;
      repoConfigExists = Boolean(res.exists);
      lockSummary = res.lockSummary || null;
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
      lockfileEnabled = cfg.lockfile !== false;
      const guard = cfg.branchGuards?.[environment.toLowerCase()];
      blockedBranchesText = (guard?.blockedBranches || []).join(", ");
      blockedBranchesDirty = false;
      initialTeamSnapshot = buildTeamSnapshot({
        dialect: cfg.dialect,
        baseDir,
        databases: selectedDatabases,
        databaseSchemas: selectedSchemasByDb,
        schemasInclude: selectedSchemasByDb["(default)"]?.length
          ? selectedSchemasByDb["(default)"]
          : selectedSchemas,
        types: selectedTypes,
        excludePatterns: excludePatternsText.split(","),
        stripTablespace,
        stripStorage,
        stripOwner,
        lineEnding,
        lockfileEnabled,
      });
      if (!defaultDatabase.trim() && res.lockSummary?.defaultDatabase) {
        defaultDatabase = res.lockSummary.defaultDatabase;
      }
      if (announce) {
        const parts: string[] = [];
        if (res.exists) parts.push("Loaded team .dbsync.json");
        if (res.lockSummary?.exists) {
          parts.push(
            `Found .dbsync.lock (${res.lockSummary.objectCount.toLocaleString()} objects — ready without initial sync!)`,
          );
        }
        if (parts.length > 0) statusMsg = parts.join(" · ");
      }
      await loadRemotes(cleaned);
    } catch (e) {
      errMsg = String(e);
    }
  }

  async function handleExportLockfile() {
    if (!workspace) return;
    errMsg = "";
    statusMsg = "";
    busy = true;
    try {
      const res = await invoke<{ ok: boolean; summary: LockfileSummary }>("dbsync/lockfile/export", {
        workspaceId: workspace.id,
      });
      lockSummary = res.summary || null;
      statusMsg = `Exported ${(res.summary?.objectCount || 0).toLocaleString()} object(s) to .dbsync.lock (ready to stage & commit).`;
      onGitChanged?.();
    } catch (e) {
      errMsg = String(e);
    } finally {
      busy = false;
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
    const rName = remoteName.trim() || "origin";
    repoPath = target;
    busy = true;
    try {
      const res = await invoke<{ remotes: RemoteInfo[] }>("dbsync/git/remote/set", {
        repoPath: target,
        name: rName,
        url: remoteUrl.trim(),
      });
      remotes = res.remotes || [];
      remoteName = rName;
      statusMsg = `Saved remote "${rName}" → ${remoteUrl.trim()}`;
      onGitChanged?.();
    } catch (e) {
      errMsg = String(e);
    } finally {
      busy = false;
    }
  }

  async function handleRemoveRemote(rName: string) {
    errMsg = "";
    statusMsg = "";
    const target = cleanPath(repoPath);
    if (!target) return;
    busy = true;
    try {
      const res = await invoke<{ remotes: RemoteInfo[] }>("dbsync/git/remote/remove", {
        repoPath: target,
        name: rName,
      });
      remotes = res.remotes || [];
      if (remoteName === rName) {
        remoteName = "origin";
        remoteUrl = "";
      }
      statusMsg = `Removed remote "${rName}"`;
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
      await loadRepoConfig(target, activeDialect, true);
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
      errMsg = "Select a DBX connection in the Repository & Git tab first.";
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
      if (target) {
        await invoke("dbsync/workspaces/save", { ...tempWs });
      }
      const scope = await discoverDatabaseScope(tempWs, defaultDatabase.trim() || undefined);
      availableDatabases = scope.databases;
      if (availableDatabases.length > 0 && selectedDatabases.length === 0 && defaultDatabase.trim()) {
        const match = availableDatabases.find((d) => d.toLowerCase() === defaultDatabase.trim().toLowerCase());
        if (match) selectedDatabases = [match];
      }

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
      activeTab = "repo";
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
      const existing = await invoke<{
        config: TeamConfig;
        exists: boolean;
        lockSummary?: LockfileSummary;
      }>("dbsync/config/get", {
        repoPath: ws.repoPath,
        dialect: ws.dialect,
      });
      // Safety for New Workspace onboarding: if user pasted a cloned repo path and clicked Save
      // directly without blurring the input first, preserve the existing team .dbsync.json instead
      // of overwriting it with blank form defaults.
      const preserveExistingTeamConfig =
        !workspace && existing.exists && loadedConfigPath !== ws.repoPath;

      if (!ws.defaultDatabase && existing.lockSummary?.defaultDatabase) {
        ws.defaultDatabase = existing.lockSummary.defaultDatabase;
      }

      const nextSchemasInclude = selectedSchemasByDb["(default)"]?.length
        ? selectedSchemasByDb["(default)"]
        : selectedSchemas;
      const nextTeamSnapshot = buildTeamSnapshot({
        dialect: ws.dialect,
        baseDir,
        databases: selectedDatabases,
        databaseSchemas: selectedSchemasByDb,
        schemasInclude: nextSchemasInclude,
        types: selectedTypes,
        excludePatterns: excludePatternsText.split(","),
        stripTablespace,
        stripStorage,
        stripOwner,
        lineEnding,
        lockfileEnabled,
      });

      // Only write .dbsync.json when creating it for the first time OR when a shared team-config
      // field actually changed. Saving local-only settings (workspace name, DBX connection, polling,
      // environment tag) never touches .dbsync.json and prevents accidental commits by non-maintainers.
      const teamConfigUnchanged =
        existing.exists &&
        loadedConfigPath === ws.repoPath &&
        nextTeamSnapshot === initialTeamSnapshot &&
        !blockedBranchesDirty;

      let cfg: TeamConfig;
      let shouldSaveTeamConfig = true;
      if (preserveExistingTeamConfig || teamConfigUnchanged) {
        cfg = existing.config;
        shouldSaveTeamConfig = false;
      } else {
        const guards = { ...(existing.config.branchGuards || {}) };
        if (blockedBranchesDirty || !existing.exists) {
          const blocked = blockedBranchesText
            .split(",")
            .map((s) => s.trim())
            .filter(Boolean);
          if (blocked.length > 0) {
            guards[ws.environment.toLowerCase()] = { blockedBranches: blocked };
          } else {
            delete guards[ws.environment.toLowerCase()];
          }
        }
        const cleanedDbSchemas: Record<string, string[]> = {};
        for (const [k, v] of Object.entries(selectedSchemasByDb)) {
          if (k !== "(default)" && v.length > 0) {
            cleanedDbSchemas[k] = v;
          }
        }
        cfg = {
          ...existing.config,
          version: 1,
          dialect: ws.dialect,
          baseDir: baseDir.trim() || undefined,
          databases: selectedDatabases,
          databaseSchemas: Object.keys(cleanedDbSchemas).length > 0 ? cleanedDbSchemas : undefined,
          schemas: {
            ...existing.config.schemas,
            include: nextSchemasInclude,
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
          lockfile: lockfileEnabled,
        };
      }

      await invoke("dbsync/workspaces/save", { ...ws });
      if (shouldSaveTeamConfig) {
        await invoke("dbsync/config/save", { repoPath: ws.repoPath, config: cfg });
      }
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
    <div class="modal" role="dialog" aria-modal="true" aria-label="Workspace Settings">
      <header class="modal-header">
        <div class="head-title">
          <span class="head-icon"><Icon name="settings" size={15} /></span>
          <div>
            <h2>{workspace ? "Workspace Settings" : "New Workspace"}</h2>
            <p class="head-sub">{activeDialect} · {environment}</p>
          </div>
        </div>
        <button class="btn btn-ghost btn-icon" type="button" onclick={onClose} title="Close">
          <Icon name="x" size={15} />
        </button>
      </header>

      <div class="tab-bar" role="tablist">
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "repo"}
          class={["tab-btn", activeTab === "repo" && "active"]}
          onclick={() => (activeTab = "repo")}
        >
          <Icon name="branch" size={13} />
          <span>Repository &amp; Git</span>
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "scope"}
          class={["tab-btn", activeTab === "scope" && "active"]}
          onclick={() => (activeTab = "scope")}
        >
          <Icon name="database" size={13} />
          <span>DB Scope &amp; Filters</span>
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={activeTab === "sync"}
          class={["tab-btn", activeTab === "sync" && "active"]}
          onclick={() => (activeTab = "sync")}
        >
          <Icon name="shield" size={13} />
          <span>Sync &amp; Guards</span>
        </button>
      </div>

      {#if errMsg}
        <div class="banner err">{errMsg}</div>
      {/if}
      {#if statusMsg}
        <div class="banner ok">{statusMsg}</div>
      {/if}

      <div class="modal-body">
        {#if activeTab === "repo"}
          <div class="grid2">
            <label class="field">
              <span class="label">Workspace Name</span>
              <input class="input" bind:value={name} placeholder="Core PG Dev" />
            </label>
            <label class="field">
              <span class="label">DBX Connection ({activeDialect})</span>
              <select class="select" bind:value={connectionId}>
                {#each connections as conn (conn.id)}
                  <option value={conn.id}>
                    {conn.name} ({conn.dialect || conn.dbType || "?"})
                  </option>
                {/each}
              </select>
            </label>
          </div>

          <label class="field">
            <span class="label">Local Git Repository Path</span>
            <div class="inline">
              <input
                class="input flex1"
                bind:value={repoPath}
                placeholder="D:/repos/my-db-schema"
                onblur={() => {
                  const cleaned = cleanPath(repoPath);
                  if (cleaned && cleaned !== loadedConfigPath) {
                    repoPath = cleaned;
                    void loadRepoConfig(cleaned, activeDialect, !workspace);
                  }
                }}
              />
              <button class="btn" type="button" disabled={busy} onclick={handleGitInit}>
                git init
              </button>
            </div>
            {#if !workspace && (repoConfigExists || lockSummary?.exists)}
              <div class="repo-detect-hint">
                {#if repoConfigExists}<span>✓ .dbsync.json loaded</span>{/if}
                {#if lockSummary?.exists}
                  <span>✓ .dbsync.lock ({lockSummary.objectCount.toLocaleString()} objs — skip initial sync)</span>
                {/if}
              </div>
            {/if}
          </label>

          <div class="grid2">
            <label class="field">
              <span class="label">Subfolder (optional baseDir)</span>
              <input class="input" bind:value={baseDir} placeholder="database (optional)" />
            </label>
            <label class="field">
              <span class="label">Default Database</span>
              <input class="input" bind:value={defaultDatabase} placeholder="postgres" />
            </label>
          </div>

          <div class="divider"></div>

          <label class="field">
            <span class="label">Clone Remote into Path (uses OS SSH / Credential Manager)</span>
            <div class="inline">
              <input
                class="input flex1"
                bind:value={cloneUrl}
                placeholder="git@host:org/db-schema.git or https://…"
              />
              <button class="btn" type="button" disabled={busy} onclick={handleGitClone}>
                git clone
              </button>
            </div>
          </label>

          <div class="field">
            <span class="label">Git Remotes</span>
            <div class="inline">
              <input
                class="input remote-name-input"
                bind:value={remoteName}
                placeholder="origin"
              />
              <input
                class="input flex1"
                bind:value={remoteUrl}
                placeholder="git@host:org/repo.git or https://host/org/repo.git"
              />
              <button class="btn" type="button" disabled={busy} onclick={handleSaveRemote}>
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
                      class="btn btn-ghost btn-xs remote-del"
                      disabled={busy}
                      onclick={() => handleRemoveRemote(r.name)}
                    >
                      Remove
                    </button>
                  </div>
                {/each}
              </div>
            {/if}
          </div>

          <div class="divider"></div>

          <div class="lock-card">
            <div class="lock-card-info">
              <span class="label">Team Sync Lockfile (<code>.dbsync.lock</code>)</span>
              <span class="lock-card-sub">
                {#if lockSummary?.exists}
                  Present in repo · {lockSummary.objectCount.toLocaleString()} object(s). Updated automatically on plugin Commit.
                {:else}
                  Not in repo yet. Lets teammates skip initial full sync after <code>git pull</code>.
                {/if}
              </span>
            </div>
            <div class="inline">
              <label class={["chip", lockfileEnabled && "checked"]}>
                <input type="checkbox" bind:checked={lockfileEnabled} /> Enabled
              </label>
              {#if workspace}
                <button
                  class="btn"
                  type="button"
                  disabled={busy}
                  onclick={handleExportLockfile}
                  title="Write full local sync state to .dbsync.lock (for existing repos or CLI git commits)"
                >
                  <Icon name="sync" size={12} />
                  <span>{lockSummary?.exists ? "Sync .dbsync.lock" : "Generate .dbsync.lock"}</span>
                </button>
              {/if}
            </div>
          </div>
        {:else if activeTab === "scope"}
          <div class="scope-bar">
            <span class="scope-hint">
              Discover databases &amp; schemas live from the selected DBX connection.
            </span>
            <button class="btn btn-primary" type="button" disabled={busy} onclick={handleDiscover}>
              <Icon name="refresh" size={12} class={busy ? "spin" : ""} />
              <span>{busy ? "Discovering…" : "Discover DBs & Schemas"}</span>
            </button>
          </div>

          {#if activeDialect === "postgres" && availableDatabases.length > 0}
            <div class="field">
              <span class="label">Databases (empty = default DB only)</span>
              <div class="chips">
                {#each availableDatabases as db}
                  <label class={["chip", selectedDatabases.includes(db) && "checked"]}>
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
              <span class="label">Schemas Whitelist (empty = all non-system schemas)</span>
              {#if Object.keys(availableSchemasByDb).length > 0}
                <input
                  class="input mini-input"
                  placeholder="Filter schemas…"
                  bind:value={schemaFilter}
                />
              {/if}
            </div>
            {#if activeDialect === "postgres" && selectedDatabases.length > 1}
              <div class="multi-hint">
                Multi-DB active → files saved per DB: <code>&lt;database&gt;/&lt;schema&gt;/&lt;type&gt;/&lt;name&gt;.sql</code>
              </div>
            {/if}
            {#if Object.keys(availableSchemasByDb).length > 0}
              <div class="per-db-groups">
                {#each discoveryTargetDbs as dbKey (dbKey)}
                  <div class="db-group">
                    <div class="db-group-head">
                      <strong>{dbKey}</strong>
                      <div class="db-group-right">
                        <span class="db-group-meta">{(selectedSchemasByDb[dbKey] || []).length} selected</span>
                        {#if availableSchemasByDb[dbKey]?.length}
                          <button
                            type="button"
                            class="link-btn"
                            onclick={() =>
                              (selectedSchemasByDb = {
                                ...selectedSchemasByDb,
                                [dbKey]: [...(availableSchemasByDb[dbKey] || [])],
                              })}
                          >
                            All
                          </button>
                          <button
                            type="button"
                            class="link-btn"
                            onclick={() =>
                              (selectedSchemasByDb = { ...selectedSchemasByDb, [dbKey]: [] })}
                          >
                            Clear
                          </button>
                        {/if}
                      </div>
                    </div>
                    {#if discoveryErrorsByDb[dbKey]}
                      <div class="banner err">{discoveryErrorsByDb[dbKey]}</div>
                    {:else if !availableSchemasByDb[dbKey]}
                      <div class="db-group-meta">Click "Discover DBs &amp; Schemas" to load schemas for {dbKey}.</div>
                    {:else}
                      <div class="chips scroll">
                        {#each filterSchemaList(availableSchemasByDb[dbKey]) as sc}
                          <label class={["chip", (selectedSchemasByDb[dbKey] || []).includes(sc) && "checked"]}>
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
                class="input"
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
            <div class="inline-between">
              <span class="label">Object Types ({selectedTypes.length}/{ALL_OBJECT_TYPES.length})</span>
              <div class="inline">
                <button type="button" class="link-btn" onclick={() => (selectedTypes = [...ALL_OBJECT_TYPES])}>All</button>
                <button type="button" class="link-btn" onclick={() => (selectedTypes = [])}>None</button>
              </div>
            </div>
            <div class="chips">
              {#each ALL_OBJECT_TYPES as t}
                <label class={["chip", selectedTypes.includes(t) && "checked"]}>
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
            <span class="label">Exclude Name Patterns (comma-separated globs)</span>
            <input
              class="input"
              bind:value={excludePatternsText}
              placeholder="tmp_*, *_backup"
            />
          </label>
        {:else}
          <div class="field">
            <span class="label">Portable DDL Normalization</span>
            <div class="chips">
              <label class={["chip", stripTablespace && "checked"]}>
                <input type="checkbox" bind:checked={stripTablespace} /> Strip TABLESPACE
              </label>
              <label class={["chip", stripStorage && "checked"]}>
                <input type="checkbox" bind:checked={stripStorage} /> Strip STORAGE / PCTFREE
              </label>
              <label class={["chip", stripOwner && "checked"]}>
                <input type="checkbox" bind:checked={stripOwner} /> Strip OWNER TO
              </label>
            </div>
          </div>

          <div class="grid2">
            <label class="field">
              <span class="label">Line Ending</span>
              <select class="select" bind:value={lineEnding}>
                <option value="lf">LF (\n) — recommended</option>
                <option value="crlf">CRLF (\r\n)</option>
              </select>
            </label>
            <div class="field">
              <span class="label">Background Polling (while tab open)</span>
              <div class="inline">
                <label class={["chip", pollingEnabled && "checked"]}>
                  <input type="checkbox" bind:checked={pollingEnabled} /> Enabled
                </label>
                <input
                  class="input mini-num"
                  type="number"
                  min="15"
                  bind:value={pollingSeconds}
                  disabled={!pollingEnabled}
                />
                <span class="unit">sec</span>
              </div>
            </div>
          </div>

          <div class="divider"></div>

          <div class="grid2">
            <label class="field">
              <span class="label">Environment Tag</span>
              <select
                class="select"
                bind:value={environment}
                onchange={() => {
                  if (!blockedBranchesDirty && loadedTeamConfig) {
                    const guard = loadedTeamConfig.branchGuards?.[environment.toLowerCase()];
                    blockedBranchesText = (guard?.blockedBranches || []).join(", ");
                  }
                }}
              >
                <option value="dev">dev</option>
                <option value="staging">staging</option>
                <option value="prod">prod</option>
              </select>
            </label>
            <label class="field">
              <span class="label">Blocked Branches for "{environment}" (Branch-Env Guard)</span>
              <input
                class="input"
                bind:value={blockedBranchesText}
                oninput={() => (blockedBranchesDirty = true)}
                placeholder="main, master, prod, production"
              />
            </label>
          </div>
        {/if}
      </div>

      <footer class="modal-footer">
        {#if workspace && onDeleted}
          <button
            class="btn btn-danger"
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
            <Icon name="trash" size={13} />
            <span>Delete Workspace</span>
          </button>
        {/if}
        <button class="btn btn-ghost" type="button" onclick={onClose}>Cancel</button>
        <button class="btn btn-primary" type="button" disabled={busy} onclick={handleSave}>
          <Icon name="check" size={13} />
          <span>Save Settings</span>
        </button>
      </footer>
    </div>
  </div>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.54);
    backdrop-filter: blur(2px);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 85;
    padding: 16px;
  }
  .modal {
    width: min(720px, 96vw);
    max-height: 88vh;
    display: flex;
    flex-direction: column;
    border-radius: var(--radius-lg);
    overflow: hidden;
    background: var(--surface-elevated);
    box-shadow: var(--shadow-modal);
  }
  .modal-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 10px 14px;
    border-bottom: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .head-title {
    display: flex;
    align-items: center;
    gap: 10px;
  }
  .head-icon {
    width: 28px;
    height: 28px;
    border-radius: 7px;
    background: var(--surface-2);
    color: var(--fg);
    display: inline-flex;
    align-items: center;
    justify-content: center;
  }
  h2 {
    margin: 0;
    font-size: 13.5px;
    font-weight: 600;
  }
  .head-sub {
    margin: 1px 0 0;
    font-size: 11px;
    color: var(--fg-muted);
    font-family: var(--font-mono);
  }
  .tab-bar {
    display: flex;
    gap: 2px;
    padding: 0 12px;
    border-bottom: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .tab-btn {
    border: 0;
    border-bottom: 2px solid transparent;
    background: transparent;
    color: var(--fg-muted);
    font-family: inherit;
    font-size: 12px;
    font-weight: 500;
    padding: 8px 12px;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    margin-bottom: -1px;
  }
  .tab-btn:hover {
    color: var(--fg);
  }
  .tab-btn.active {
    color: var(--accent-fg);
    border-bottom-color: var(--accent);
  }
  .modal-body {
    padding: 14px 16px;
    overflow: auto;
    display: flex;
    flex-direction: column;
    gap: 12px;
    min-height: 300px;
  }
  .modal-footer {
    display: flex;
    align-items: center;
    justify-content: flex-end;
    gap: 8px;
    padding: 10px 14px;
    border-top: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .banner {
    padding: 7px 14px;
    font-size: 11.5px;
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
  }
  .banner.err {
    background: var(--danger-soft);
    color: var(--danger);
  }
  .banner.ok {
    background: var(--ok-soft);
    color: var(--ok);
  }
  .grid2 {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 10px;
  }
  .field {
    display: flex;
    flex-direction: column;
    gap: 5px;
  }
  .label {
    font-size: 11px;
    font-weight: 600;
    color: var(--fg-muted);
  }
  .inline {
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .inline-between {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  }
  .flex1 {
    flex: 1;
    min-width: 0;
  }
  .divider {
    height: 1px;
    background: var(--border);
    margin: 2px 0;
  }
  .remote-name-input {
    width: 90px;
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
    justify-content: space-between;
    gap: 8px;
    padding: 5px 8px;
    border-radius: var(--radius-md);
    border: 1px solid var(--border);
    background: var(--surface-1);
  }
  .remote-pick {
    border: 0;
    background: transparent;
    color: var(--fg);
    display: flex;
    align-items: center;
    gap: 8px;
    cursor: pointer;
    min-width: 0;
    flex: 1;
    text-align: left;
    font-family: inherit;
    font-size: 11.5px;
    padding: 0;
  }
  .remote-url {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .remote-del {
    color: var(--danger);
  }
  .scope-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 8px 10px;
    border-radius: var(--radius-md);
    border: 1px solid var(--border);
    background: var(--surface-1);
  }
  .scope-hint {
    font-size: 11.5px;
    color: var(--fg-muted);
  }
  .chips {
    display: flex;
    flex-wrap: wrap;
    gap: 5px;
  }
  .chips.scroll {
    max-height: 130px;
    overflow: auto;
    padding-top: 2px;
  }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    padding: 3px 8px;
    border-radius: var(--radius-sm);
    border: 1px solid var(--border);
    background: var(--surface-1);
    font-size: 11.5px;
    font-family: var(--font-mono);
    cursor: pointer;
    user-select: none;
  }
  .chip.checked {
    background: var(--accent-soft);
    border-color: var(--accent-border);
    color: var(--accent-fg);
  }
  .per-db-groups {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .db-group {
    padding: 8px 10px;
    border-radius: var(--radius-md);
    border: 1px solid var(--border);
    background: var(--surface-1);
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .db-group-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    font-size: 12px;
  }
  .db-group-right {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .db-group-meta {
    font-size: 11px;
    color: var(--fg-muted);
  }
  .multi-hint {
    font-size: 11px;
    color: var(--fg-muted);
  }
  .multi-hint code {
    font-family: var(--font-mono);
    font-size: 10.5px;
  }
  .link-btn {
    border: 0;
    background: transparent;
    color: var(--accent-fg);
    cursor: pointer;
    font-family: inherit;
    font-size: 11px;
    padding: 0;
  }
  .mini-input {
    width: 170px;
    height: 23px;
    font-size: 11.5px;
  }
  .mini-num {
    width: 72px;
    font-family: var(--font-mono);
  }
  .unit {
    font-size: 11.5px;
    color: var(--fg-muted);
  }
  .repo-detect-hint {
    display: flex;
    flex-wrap: wrap;
    gap: 10px;
    font-size: 11px;
    color: var(--ok);
    font-family: var(--font-mono);
  }
  .lock-card {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 9px 11px;
    border-radius: var(--radius-md);
    border: 1px solid var(--border);
    background: var(--surface-1);
    flex-wrap: wrap;
  }
  .lock-card-info {
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
    flex: 1;
  }
  .lock-card-sub {
    font-size: 11px;
    color: var(--fg-muted);
  }
  .lock-card code {
    font-family: var(--font-mono);
    font-size: 10.5px;
  }
</style>
