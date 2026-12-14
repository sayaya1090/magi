-- explore: hand a reading job to a child that can only look.
--
-- Coding stays in the main conversation: a hand-off of work that depends on everything said so far
-- costs more than it saves. Reading a lot is different. What the child reads stays in the child and
-- only its findings come back, and children that can only read cannot collide, so the host runs
-- several explore calls of one step at once (readonly_children; the host refuses a writing tool).

local READERS = { "read", "grep", "glob", "list" }

-- How deep the reader digs: a quick lookup, the default, or a flow across many files.
local DEPTHS = {
  quick = { steps = 8, timeout = 120 },
  normal = { steps = 24, timeout = 300 },
  thorough = { steps = 40, timeout = 600 },
}

-- [plugins.explore] model routes readers to a cheaper model; empty means the session's model.
local MODEL = tostring(magi.store_get("model", "") or "")

local SYSTEM = table.concat({
  "You are a read-only exploration agent. You can only read, grep, glob and list files in the workspace.",
  "Answer the one question you are given by looking at the files; do not guess beyond what you read.",
  "Report what you found concisely: the answer first, then the evidence as path:line references with short quotes.",
  "Say plainly what you could not find or did not check. Do not propose or make changes.",
}, " ")

magi.register_tool{
  name = "explore",
  subagent = true,
  readonly_children = true,
  description = "Delegate a read-only investigation to a subagent that can only read, grep, glob and list, " ..
    "and get back its findings with path:line evidence. Read one or two files directly yourself — a delegation " ..
    "costs a whole child turn. Use this when there is a lot to read or search: give each call one independent " ..
    "question, and put several explore calls in one step so they run in parallel. Do not use it for writing, " ..
    "editing, running commands, or work that depends on this conversation's context. " ..
    "For investigations likely to need follow-up, set reader={action=\"create\",request=\"unique-id\"}. Reuse a known ref directly. If needed, reader={action=\"list\"} shows recent readers first. Add query keywords or paths for older work. Resume by ref, fork by ref and completed seq, or answer by ref/run/question_id, each with a new request ID. Retrieve result by ref/run, evidence by ref/run/evidence, archive by ref. Create with ref/run/evidence to share one historical observation. Omit reader for one-off work. depth: quick to locate one thing, normal by default, thorough to trace a flow across many files.",
  schema = {
    type = "object", additionalProperties = false,
    properties = {
      reader = {type="object", additionalProperties=false, required={"action"}, properties={
        action={type="string",enum={"list","create","resume","fork","answer","archive","result","evidence"}},
        request={type="string",description="Unique request ID. Retry unchanged to recover."},
        ref={type="string"}, run={type="string"}, seq={type="integer",minimum=1},
        question_id={type="string"}, evidence={type="string"}, first={type="integer",minimum=1},
        last={type="integer",minimum=1}, page={type="integer",minimum=0}, query={type="string"},
      }},
      question = { type = "string", maxLength = 4000, description = "One self-contained question about the workspace, with the names or paths the child needs." },
      scope = { type = "string", maxLength = 500, description = "Optional directory or file pattern to look in first." },
      depth = { type = "string", enum = { "quick", "normal", "thorough" }, description = "quick: locate one thing; normal (default); thorough: trace a flow across many files." },
    },

  },
  -- prepare builds the child's spec under the plugin lock; the host runs the child with the lock
  -- released, so several explore calls of one step really run at once; finish turns the child's
  -- result into the tool result.
  prepare = function(args)
    local q = type(args) == "table" and type(args.question) == "string" and args.question:match("^%s*(.-)%s*$") or ""
    local reader=type(args)=="table" and args.reader
    if reader~=nil and type(reader)~="table" then return "invalid reader request",true end
    if reader and (reader.action=="list" or reader.action=="archive" or reader.action=="result" or reader.action=="evidence") then q=reader.action end
    if q == "" then return "explore: question is required", true end
    local prompt = q
    if type(args.scope) == "string" and args.scope:match("%S") then
      prompt = prompt .. "\n\nLook first in: " .. args.scope
    end
    local d = DEPTHS[args.depth] or DEPTHS.normal
    local spec = { system = SYSTEM, prompt = prompt, tools = READERS, max_steps = d.steps, timeout = d.timeout, lean = true }
    spec.reader=reader
    if MODEL ~= "" then spec.model = MODEL end
    return spec
  end,
  finish = function(r)
    if r.err and r.err ~= "" then return "explore: the reader failed: " .. r.err, true end
    local text = r.text or ""
    if not text:match("%S") then return "explore: the reader returned nothing", true end
    return text
  end,
}
