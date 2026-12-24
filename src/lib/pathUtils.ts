export interface ParsedObjectPath {
  fullPath: string;
  name: string;
  dir: string;
  groupKey: string;
  typeRaw: string;
  typeShort: string;
  typeTone: "table" | "view" | "routine" | "index" | "meta";
}

const TYPE_MAP: Record<string, { short: string; tone: ParsedObjectPath["typeTone"] }> = {
  tables: { short: "TBL", tone: "table" },
  views: { short: "VW", tone: "view" },
  materialized_views: { short: "MV", tone: "view" },
  indexes: { short: "IDX", tone: "index" },
  triggers: { short: "TRG", tone: "index" },
  procedures: { short: "PRC", tone: "routine" },
  functions: { short: "FNC", tone: "routine" },
  packages: { short: "PKG", tone: "routine" },
  package_bodies: { short: "PKB", tone: "routine" },
  sequences: { short: "SEQ", tone: "meta" },
  types: { short: "TYP", tone: "meta" },
};

/**
 * Formats a Git-relative DDL path (e.g. `mcgdata/mcgdata/procedures/sp_calc.sql`)
 * into a crisp name-first presentation so narrow panes never hide the object name.
 */
export function parseObjectPath(relPath: string): ParsedObjectPath {
  const clean = relPath.replace(/\\/g, "/");
  const parts = clean.split("/");
  const file = parts[parts.length - 1] || clean;
  const name = file.endsWith(".sql") ? file.slice(0, -4) : file;

  if (parts.length >= 3) {
    const typeRaw = parts[parts.length - 2];
    const meta = TYPE_MAP[typeRaw] || { short: typeRaw.slice(0, 3).toUpperCase(), tone: "meta" as const };
    const prefixParts = parts.slice(0, parts.length - 2);
    // Collapse redundant db/schema pair when identical (e.g. mcgdata/mcgdata -> mcgdata)
    const compactPrefix =
      prefixParts.length === 2 && prefixParts[0].toLowerCase() === prefixParts[1].toLowerCase()
        ? prefixParts[0]
        : prefixParts.join("/");
    return {
      fullPath: clean,
      name,
      dir: `${compactPrefix}/${typeRaw}`,
      groupKey: `${compactPrefix} · ${typeRaw}`,
      typeRaw,
      typeShort: meta.short,
      typeTone: meta.tone,
    };
  }

  const dir = parts.slice(0, -1).join("/");
  const lowerFile = file.toLowerCase();
  if (lowerFile === ".dbsync.lock") {
    return {
      fullPath: clean,
      name: file,
      dir: dir || ".",
      groupKey: dir || "root",
      typeRaw: "lock",
      typeShort: "LOCK",
      typeTone: "index",
    };
  }
  if (lowerFile === ".dbsync.json") {
    return {
      fullPath: clean,
      name: file,
      dir: dir || ".",
      groupKey: dir || "root",
      typeRaw: "config",
      typeShort: "CFG",
      typeTone: "meta",
    };
  }
  return {
    fullPath: clean,
    name,
    dir: dir || ".",
    groupKey: dir || "root",
    typeRaw: "file",
    typeShort: "SQL",
    typeTone: "meta",
  };
}

export function formatTypeLabel(type: string): string {
  return TYPE_MAP[type]?.short || type.slice(0, 3).toUpperCase();
}
