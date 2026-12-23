export type SqlTokenKind = "plain" | "kw" | "type" | "str" | "cmt" | "num" | "ident";

export interface SqlToken {
  text: string;
  kind: SqlTokenKind;
}

const KEYWORDS = new Set([
  "CREATE", "OR", "REPLACE", "TABLE", "VIEW", "MATERIALIZED", "INDEX", "UNIQUE", "TRIGGER",
  "PROCEDURE", "FUNCTION", "PACKAGE", "BODY", "SEQUENCE", "TYPE", "ALTER", "ADD", "DROP",
  "COLUMN", "CONSTRAINT", "PRIMARY", "FOREIGN", "KEY", "REFERENCES", "CHECK", "DEFAULT",
  "NOT", "NULL", "SELECT", "FROM", "WHERE", "JOIN", "INNER", "LEFT", "RIGHT", "FULL", "OUTER",
  "CROSS", "ON", "USING", "AS", "IS", "IN", "OUT", "INOUT", "AND", "GROUP", "ORDER", "BY",
  "HAVING", "LIMIT", "OFFSET", "UNION", "ALL", "DISTINCT", "CASE", "WHEN", "THEN", "ELSE",
  "ELSIF", "ELSEIF", "END", "IF", "BEGIN", "DECLARE", "RETURN", "RETURNS", "LOOP", "FOR",
  "WHILE", "EXIT", "CONTINUE", "INSERT", "INTO", "VALUES", "UPDATE", "SET", "DELETE", "MERGE",
  "COMMIT", "ROLLBACK", "TRANSACTION", "WITH", "RECURSIVE", "CASCADE", "RESTRICT", "EXISTS",
  "BEFORE", "AFTER", "INSTEAD", "OF", "EACH", "ROW", "STATEMENT", "EXECUTE", "PERFORM",
  "RAISE", "EXCEPTION", "PRAGMA", "CURSOR", "OPEN", "FETCH", "CLOSE", "BULK", "COLLECT",
  "LANGUAGE", "PLPGSQL", "SQL", "VOLATILE", "STABLE", "IMMUTABLE", "SECURITY", "DEFINER",
  "INVOKER", "COMMENT", "GRANT", "REVOKE", "OWNER", "TO", "PARTITION", "GENERATED", "ALWAYS",
  "IDENTITY", "START", "INCREMENT", "MINVALUE", "MAXVALUE", "CACHE", "CYCLE", "NO", "TRUE",
  "FALSE", "ASC", "DESC", "NULLS", "FIRST", "LAST", "OVER", "BETWEEN", "LIKE", "ILIKE",
  "SIMILAR", "CAST", "COALESCE", "NULLIF", "GREATEST", "LEAST", "COUNT", "SUM", "AVG", "MIN",
  "MAX", "NVL", "DECODE", "SYSDATE", "CURRENT_TIMESTAMP", "NOW", "CONCURRENTLY", "ONLY",
]);

const TYPES = new Set([
  "INT", "INT2", "INT4", "INT8", "INTEGER", "BIGINT", "SMALLINT", "SERIAL", "BIGSERIAL",
  "NUMERIC", "DECIMAL", "NUMBER", "FLOAT", "FLOAT4", "FLOAT8", "DOUBLE", "REAL", "PRECISION",
  "VARCHAR", "VARCHAR2", "NVARCHAR", "NVARCHAR2", "CHAR", "NCHAR", "CHARACTER", "VARYING",
  "TEXT", "CLOB", "NCLOB", "BLOB", "RAW", "BYTEA", "BOOLEAN", "BOOL", "DATE", "TIME",
  "TIMESTAMP", "TIMESTAMPTZ", "INTERVAL", "UUID", "JSON", "JSONB", "XML", "SYS_REFCURSOR",
  "PLS_INTEGER", "BINARY_INTEGER", "ROWID", "RECORD", "SETOF", "VOID", "TRIGGER",
]);

const TOKEN_RE =
  /(--[^\n]*|\/\*[\s\S]*?\*\/|'(?:''|[^'])*'|"(?:""|[^"])*"|\b\d+(?:\.\d+)?\b|\b[A-Za-z_][A-Za-z0-9_$#]*\b)/g;

/**
 * Fast single-line SQL tokenizer for PostgreSQL & Oracle PL/SQL (zero dependencies).
 */
export function tokenizeSqlLine(line: string): SqlToken[] {
  if (!line) return [];
  const out: SqlToken[] = [];
  let last = 0;
  TOKEN_RE.lastIndex = 0;
  let m: RegExpExecArray | null;
  while ((m = TOKEN_RE.exec(line)) !== null) {
    if (m.index > last) {
      out.push({ text: line.slice(last, m.index), kind: "plain" });
    }
    const raw = m[0];
    let kind: SqlTokenKind = "plain";
    if (raw.startsWith("--") || raw.startsWith("/*")) {
      kind = "cmt";
    } else if (raw.startsWith("'")) {
      kind = "str";
    } else if (raw.startsWith('"')) {
      kind = "ident";
    } else if (raw.charCodeAt(0) >= 48 && raw.charCodeAt(0) <= 57) {
      kind = "num";
    } else {
      const upper = raw.toUpperCase();
      if (KEYWORDS.has(upper)) kind = "kw";
      else if (TYPES.has(upper)) kind = "type";
    }
    out.push({ text: raw, kind });
    last = m.index + raw.length;
  }
  if (last < line.length) {
    out.push({ text: line.slice(last), kind: "plain" });
  }
  return out;
}
