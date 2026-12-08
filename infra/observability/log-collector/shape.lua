-- Builds the record sent to VictoriaLogs from a CRI log line.
--
-- The tag is "kube." plus the file path with "/" replaced by ".", so it ends
-- in "containers.<pod>_<namespace>_<container>-<container id>.log". The
-- kubelet names these files; Kubernetes names cannot contain "_", so the split
-- below is unambiguous. The log line itself is copied as one opaque string and
-- never looked into: whatever it contains, the record has exactly the fields
-- built here.

-- Longest line kept, in bytes. VictoriaLogs accepts 256 KiB per JSON line
-- (-insert.maxLineSizeBytes) and escaping can grow a line six-fold.
local MAX_LINE = 32768
-- agents-untrusted gets less (see the throttle filter in fluent-bit.yaml).
local MAX_LINE_UNTRUSTED = 4096

-- Cut s to at most n bytes without splitting a UTF-8 sequence.
local function truncate(s, n)
  if #s <= n then
    return s, false
  end
  local cut = n
  -- Step back over continuation bytes (10xxxxxx) to a character start.
  while cut > 0 do
    local b = s:byte(cut + 1)
    if b == nil or b < 0x80 or b >= 0xC0 then
      break
    end
    cut = cut - 1
  end
  return s:sub(1, cut), true
end

function shape(tag, timestamp, record)
  local file = tag:match("containers%.([^/]+)$")
  if file == nil then
    return -1, timestamp, record
  end
  local pod, namespace, container = file:match("^([^_]+)_([^_]+)_(.+)%-%x+%.log$")
  if pod == nil then
    return -1, timestamp, record
  end

  local line = record["log"]
  if type(line) ~= "string" or line == "" then
    return -1, timestamp, record
  end
  local max = MAX_LINE
  if namespace == "agents-untrusted" then
    max = MAX_LINE_UNTRUSTED
  end
  local truncated
  line, truncated = truncate(line, max)

  local out = {
    log = line,
    namespace = namespace,
    pod = pod,
    container = container,
    -- From the CRI prefix (written by the runtime), not from the content.
    stream = (record["stream"] == "stderr") and "stderr" or "stdout",
  }
  if truncated then
    out["truncated"] = "true"
  end
  -- An agent service runs as Deployment <service> (docs/deploy-api.md), so
  -- its pods are named <service>-<replicaset hash>-<suffix>.
  if namespace == "services" then
    local service = pod:match("^(.+)%-%w+%-%w+$")
    if service ~= nil then
      out["service"] = service
    end
  end
  return 2, timestamp, out
end
