local flag = ...
-- 로컬 임베딩 서버 연결 및 백그라운드 컨테이너/모델 프로비저닝.
-- 이미 떠 있는 루프백 서버가 있으면 즉시 연결하고(magi.set_embed_endpoint), 없으면 docker/podman 으로
-- magi-engram-embed 컨테이너(amd64는 TEI, arm64는 ollama/ollama) 기동과 bge-m3 모델 내려받기를 백그라운드 파이프(magi.pipe)로
-- 진행한다. 준비가 끝날 때까지 회상은 어휘 검색으로 동작하며 턴을 블로킹하지 않는다.
-- config.toml 에 embed_model 을 직접 둔 사용자는 그 설정을 존중해 손대지 않는다.
local EMBED_DEFAULT_URL = "http://127.0.0.1:11434/v1"
local EMBED_FALLBACK_URL = "http://127.0.0.1:11435/v1"
local EMBED_DEFAULT_MODEL = "bge-m3"
local EMBED_CONTAINER = "magi-engram-embed"
local EMBED_VOLUME = "magi-engram-ollama:/root/.ollama"
local EMBED_IMAGE = "ollama/ollama"
local EMBED_TEI_IMAGE = "ghcr.io/huggingface/text-embeddings-inference:cpu-1.9.4"
local EMBED_TEI_VOLUME = "magi-engram-tei:/data"
local EMBED_TEI_MODEL = "BAAI/bge-m3"
local EMBED_TEI_REVISION = "5617a9f61b028005a4858fdac845db406aefb181"
local embed_state = { why = "아직 확인하지 않았습니다" }
local embed_bg = { pipe = nil, stage = nil, rt = nil, arch = nil, want = nil, url = nil }

local function embed_setting(key)
  local v = magi.store_get(key)
  if v == nil then return nil end
  v = tostring(v)
  if v == "" then return nil end
  return v
end

local function embed_target_url()
  return embed_setting("embed_url") or embed_setting("embed_managed_url") or EMBED_DEFAULT_URL
end

-- 사용자가 config.toml 에 embed_model 을 직접 정했는가. 읽을 수 없으면(설정 경로 없음 등) 아니라고 본다.
local function user_embed_configured()
  local ok, v = pcall(magi.get_config_key, "embed_model", "")
  return ok and v ~= nil and tostring(v) ~= ""
end

local function in_test_env()
  if type(magi.in_test) == "function" and magi.in_test() then
    return true
  end
  if flag("in_test", false) then
    return true
  end
  return false
end

local function embed_close_pipe()
  if embed_bg.pipe then
    pcall(embed_bg.pipe.close)
    embed_bg.pipe = nil
  end
end

-- 서버 아키텍처로 이미지를 한 번에 정한다(docs/ENGRAM_MEMORY §11.2). 차례로 시도하는 폴백은 없다.
local function embed_image_for(arch)
  if arch == "amd64" then return EMBED_TEI_IMAGE end
  if arch == "arm64" then return EMBED_IMAGE end
  return nil
end

local function embed_is_tei(img)
  return img ~= nil and img:find("text-embeddings-inference", 1, true) ~= nil
end

-- 컨테이너 런타임(docker -> podman)과 데몬 아키텍처(Server.Arch)를 감지해 캐시한다.
local function embed_select_runtime(force)
  if force then
    magi.store_set("embed_runtime", "")
    magi.store_set("embed_arch", "")
    magi.store_set("embed_image", "")
  end
  local cached_rt = embed_setting("embed_runtime")
  if cached_rt then
    local r = magi.exec(cached_rt, { "version", "--format", "{{.Server.Arch}}" }, { timeout = "5s" })
    if r and r.code == 0 then
      local arch = (r.stdout or ""):gsub("%s+", "")
      if arch == "" then arch = "unknown" end
      -- 기록된 값을 믿지 않는다. TEI 이전 판은 아키텍처와 무관하게 ollama/ollama 를 기록했다.
      local img = embed_image_for(arch)
      magi.store_set("embed_arch", arch)
      magi.store_set("embed_image", img or "")
      return cached_rt, arch, img
    end
  end
  for _, cand in ipairs({ "docker", "podman" }) do
    local r = magi.exec(cand, { "version", "--format", "{{.Server.Arch}}" }, { timeout = "5s" })
    if r and r.code == 0 then
      local arch = (r.stdout or ""):gsub("%s+", "")
      if arch == "" then arch = "unknown" end
      magi.store_set("embed_runtime", cand)
      magi.store_set("embed_arch", arch)
      local img = embed_image_for(arch)
      magi.store_set("embed_image", img or "")
      return cand, arch, img
    end
  end
  return nil, nil, nil
end

-- TEI 는 /models 가 없고(404) /info 의 model_id 가 모델을 말한다(cpu-1.9.4 실측).
local function embed_probe_info(base, want)
  local root = base:gsub("/+$", ""):gsub("/v1$", "")
  local r = magi.http{ url = root .. "/info", timeout = "2s" }
  if not r or r.status ~= 200 then return nil end
  local doc = magi.json_decode(r.body or "")
  local id = type(doc) == "table" and doc.model_id
  if type(id) ~= "string" then return nil end
  if id == want or id:match("[^/]+$") == want then return id end
  return nil
end

-- base 의 /models 에서 want 모델(태그 포함, 예: bge-m3:latest)을 찾아 그 id 를 돌려준다.
-- Ollama 는 설치된 모델이 0개일 때 {"object":"list","data":null} 을 반환하므로 이를 빈 목록으로 처리한다.
local function embed_probe(base, want)
  -- This runs on the user_message and turn_finished paths with the plugin lock held.
  local r, err = magi.http{ url = (base:gsub("/+$", "")) .. "/models", timeout = "2s" }
  if not r then return nil, tostring(err) end
  if r.status ~= 200 then
    local info_id = embed_probe_info(base, want)
    if info_id then return info_id end
    return nil, "HTTP " .. tostring(r.status)
  end
  local doc = magi.json_decode(r.body or "")
  if type(doc) ~= "table" or (type(doc.data) ~= "table" and doc.object ~= "list") then
    return nil, "모델 목록 형식이 아닙니다"
  end
  for _, m in ipairs(type(doc.data) == "table" and doc.data or {}) do
    local id = type(m) == "table" and tostring(m.id or "") or ""
    if id == want or id:sub(1, #want + 1) == want .. ":" then return id end
  end
  return nil, want .. " 모델이 없습니다"
end

local function embed_connect()
  if user_embed_configured() then
    embed_state = { why = "config.toml 의 embed_model 설정을 사용합니다(플러그인은 연결하지 않음)" }
    return false
  end
  local url = embed_target_url()
  local want = embed_setting("embed_model") or EMBED_DEFAULT_MODEL
  local id, why = embed_probe(url, want)
  if not id and embed_setting("embed_url") == nil and url ~= EMBED_DEFAULT_URL then
    local def_id = embed_probe(EMBED_DEFAULT_URL, want)
    if def_id then
      url = EMBED_DEFAULT_URL
      id = def_id
    end
  end
  if not id then
    embed_state = { url = url, why = why }
    return false
  end
  local ok, err = magi.set_embed_endpoint(url, id)
  if not ok then
    embed_state = { url = url, why = tostring(err) }
    return false
  end
  embed_close_pipe()
  embed_bg.stage = nil
  embed_state = { url = url, model = id }
  return true
end

local function embed_launch_pull(rt, arch, url, want)
  embed_close_pipe()
  local cur = magi.exec(rt, { "inspect", "--format", "{{.Config.Image}}", EMBED_CONTAINER }, { timeout = "5s" })
  local cur_img = cur and cur.code == 0 and (cur.stdout or ""):gsub("%s+", "") or ""
  if embed_is_tei(cur_img ~= "" and cur_img or embed_setting("embed_image")) then
    -- TEI 는 기동 인자로 모델을 받는다. 이 주소의 서버가 TEI 가 아니라는 뜻이므로 받을 곳이 없다.
    embed_bg.stage = nil
    embed_state = { url = url, why = want .. " 모델이 없습니다 (이 주소의 서버는 임베딩 컨테이너가 아닙니다)" }
    return false
  end
  local p, err = magi.pipe(rt, { "exec", EMBED_CONTAINER, "ollama", "pull", want }, { idle = "10m" })
  if not p then
    embed_bg.stage = nil
    embed_state = { url = url, why = want .. " 모델이 없습니다 (내려받기 시작 실패: " .. tostring(err) .. ")" }
    return false
  end
  embed_bg = { pipe = p, stage = "pull", rt = rt, arch = arch, want = want, url = url }
  embed_state = { url = url, why = want .. " 모델이 없습니다 — 백그라운드에서 내려받는 중 (" .. rt .. "/" .. arch .. ")" }
  magi.log("engram: 임베딩 모델 백그라운드 내려받기 시작 — " .. want .. " (" .. rt .. "/" .. arch .. ")")
  return false
end

local function embed_start(explicit)
  if user_embed_configured() then
    embed_state = { why = "config.toml 의 embed_model 설정을 사용합니다(플러그인은 연결하지 않음)" }
    return false
  end
  if embed_connect() then return true end
  if not explicit and in_test_env() and embed_setting("embed_auto_start") ~= "true" then
    return false
  end
  if not explicit then
    if embed_setting("embed_url") ~= nil and embed_setting("embed_auto_start") == nil then
      return false
    end
    if not flag("embed_auto_start", true) then
      return false
    end
  end
  if embed_bg.pipe and embed_bg.pipe.alive() then
    return false
  end
  local url = embed_target_url()
  local want = embed_setting("embed_model") or EMBED_DEFAULT_MODEL
  local rt, arch, img = embed_select_runtime(false)
  if not rt then
    embed_state = { url = url, why = tostring(embed_state.why or "연결 실패") .. " (docker/podman 런타임을 찾지 못함)" }
    return false
  end
  if not img then
    embed_state = { url = url, why = "서버 아키텍처 " .. tostring(arch) .. " 에 맞는 임베딩 이미지가 없습니다. 어휘 검색으로 회상합니다" }
    return false
  end
  local ins = magi.exec(rt, { "inspect", "--format", "{{.State.Running}}", EMBED_CONTAINER }, { timeout = "5s" })
  if ins and ins.code == 0 then
    local running = (ins.stdout or ""):gsub("%s+", "") == "true"
    if not running then
      magi.exec(rt, { "start", EMBED_CONTAINER }, { timeout = "15s" })
    end
    if embed_connect() then return true end
    url = embed_target_url()
    if embed_state.why == want .. " 모델이 없습니다" then
      return embed_launch_pull(rt, arch, url, want)
    end
    embed_bg = { pipe = nil, stage = "wait", rt = rt, arch = arch, want = want, url = url }
    embed_state = { url = url, why = "컨테이너 기동 대기 중 (" .. rt .. "/" .. arch .. ")" }
    return false
  end
  -- 기본 11434 포트를 다른 로컬 서버(예: 호스트 Ollama)가 이미 쓰고 있고 모델만 없는 상태라면
  -- 포트 충돌을 피하기 위해 전용 루프백 포트(11435)로 컨테이너를 띄운다.
  if embed_setting("embed_url") == nil and url == EMBED_DEFAULT_URL and embed_state.why == want .. " 모델이 없습니다" then
    url = EMBED_FALLBACK_URL
    magi.store_set("embed_managed_url", url)
  end
  local port = url:match("^https?://[^:/]+:(%d+)") or "11434"
  local tei = embed_is_tei(img)
  local run_args = {
    "run", "-d", "--name", EMBED_CONTAINER,
    "-p", "127.0.0.1:" .. port .. ":" .. (tei and "80" or "11434"),
    "-v", tei and EMBED_TEI_VOLUME or EMBED_VOLUME,
    img,
  }
  if tei then
    run_args[#run_args + 1] = "--model-id"
    run_args[#run_args + 1] = EMBED_TEI_MODEL
    run_args[#run_args + 1] = "--revision"
    run_args[#run_args + 1] = EMBED_TEI_REVISION
  end
  local p, err = magi.pipe(rt, run_args, { idle = "10m" })
  if not p then
    embed_state = { url = url, why = "컨테이너 실행 실패: " .. tostring(err) }
    return false
  end
  embed_bg = { pipe = p, stage = "run", rt = rt, arch = arch, want = want, url = url }
  embed_state = { url = url, why = "컨테이너 준비 중 — 백그라운드에서 기동 중 (" .. rt .. "/" .. arch .. ")" }
  magi.log("engram: 임베딩 컨테이너 백그라운드 기동 시작 — " .. EMBED_CONTAINER .. " (" .. rt .. "/" .. arch .. ")")
  return false
end

local function embed_tick()
  if embed_state.model or user_embed_configured() or not embed_bg.stage then
    return embed_state.model ~= nil
  end
  if embed_bg.pipe then
    if embed_bg.pipe.alive() then
      return false
    end
    embed_close_pipe()
  end
  local stage = embed_bg.stage
  local rt, arch = embed_bg.rt, embed_bg.arch
  local want = embed_bg.want or embed_setting("embed_model") or EMBED_DEFAULT_MODEL
  local url = embed_bg.url or embed_target_url()
  if embed_connect() then
    magi.log("engram: 임베딩 서버 자동 연결 완료 — " .. tostring(embed_state.url) .. " (" .. tostring(embed_state.model) .. ")")
    return true
  end
  if stage == "run" or stage == "wait" then
    if embed_state.why == want .. " 모델이 없습니다" then
      return embed_launch_pull(rt, arch, url, want)
    end
    embed_bg.stage = "wait"
    embed_state = { url = url, why = "컨테이너 기동 대기 중 (" .. tostring(rt) .. "/" .. tostring(arch) .. ")" }
    return false
  end
  embed_bg.stage = nil
  return false
end

local function embed_status()
  local rt = embed_setting("embed_runtime")
  local arch = embed_setting("embed_arch")
  local extra = (rt and arch) and (" [" .. rt .. "/" .. arch .. "]") or ""
  if embed_state.model then
    return "engram: 임베딩 서버 연결됨 — " .. embed_state.url .. " (" .. embed_state.model .. ")" .. extra
  end
  return "engram: 임베딩 서버 미연결 — " .. (embed_state.url and (embed_state.url .. ": ") or "") .. tostring(embed_state.why) .. extra ..
    "\n의미 검색을 쓰려면 `/engram-embed start` 로 컨테이너·모델을 준비하거나, 루프백 서버에 bge-m3 를 받은 뒤 `/engram-embed connect` 를 실행하세요." ..
    "\n다른 주소·모델은 [plugins.engram] embed_url / embed_model 로 지정합니다(루프백만 허용)."
end

-- ── 임베딩 컨테이너 수명: 컴패니언 임대(lease) ───────────────────────────────
-- 컨테이너 하나를 여러 magi 프로세스(컴패니언)가 같이 쓴다. 프로세스마다 임대 한 줄을 플러그인
-- 저장소(프로세스 간 공유)에 두고 활동할 때마다 갱신한다. 종료하는 프로세스는 자기 임대를 지우고,
-- 살아 있는 임대가 하나도 남지 않으면 — 즉 연결한 컴패니언이 모두 끝나면 — 컨테이너를 멈춘다.
-- 오래 갱신되지 않은 임대(EMBED_LEASE_STALE)는 죽은 프로세스의 것으로 보고 정리한다. 오래 잠든
-- 프로세스의 임대가 그렇게 지워졌다가 다시 깨어나면, 다음 활동에서 컨테이너를 다시 띄운다.
local EMBED_LEASE_KEY = "embed_leases_v1"
local EMBED_LEASE_STALE = 6 * 3600
local embed_lease_id = magi.nonce(8)

local function embed_managed_here()
  return embed_setting("embed_url") == nil and not user_embed_configured()
end

-- lease_update(fn): 임대 표를 CAS로 고친다. fn(map, now)가 표를 바꾸고 결과를 돌려준다.
local function lease_update(fn)
  for _ = 1, 5 do
    local raw = magi.store_get(EMBED_LEASE_KEY) or ""
    local map = magi.json_decode(raw == "" and "{}" or raw)
    if type(map) ~= "table" then map = {} end
    local now = tonumber(magi.time("unix")) or 0
    local result = fn(map, now)
    local enc = next(map) == nil and "" or magi.json_encode(map)
    if magi.store_compare_exchange(EMBED_LEASE_KEY, raw, enc) then return result end
  end
  return nil
end

-- 임대를 갱신하고, 자기 임대가 사라져 있었는지(다른 프로세스가 컨테이너를 멈췄을 수 있음)를 돌려준다.
local function embed_lease_touch()
  return lease_update(function(map, now)
    local missing = map[embed_lease_id] == nil
    map[embed_lease_id] = now
    return missing
  end)
end

-- 자기 임대를 지우고, 살아 있는 다른 임대가 남았는지를 돌려준다(오래된 임대는 함께 정리).
local function embed_lease_release()
  return lease_update(function(map, now)
    map[embed_lease_id] = nil
    local alive = false
    for id, at in pairs(map) do
      if now - (tonumber(at) or 0) > EMBED_LEASE_STALE then
        map[id] = nil
      else
        alive = true
      end
    end
    return alive
  end)
end

local embed_last_health_check = 0

local function embed_activity()
  if in_test_env() then return end
  local was_missing = embed_lease_touch()
  local now = tonumber(magi.time("unix")) or 0
  -- 처음 붙는 경우(startup)가 아니라 활동 중인데 임대가 사라져 있었다면, 다른 컴패니언이 마지막으로
  -- 끝나며 컨테이너를 멈춘 것이다. 우리가 관리하는 컨테이너면 다시 띄운다.
  if was_missing and embed_state.model and embed_managed_here() then
    embed_state = { why = "다른 컴패니언 종료로 컨테이너가 멈춰 다시 기동합니다" }
    embed_start(false)
  elseif embed_state.model and embed_managed_here() and (now - embed_last_health_check) >= 60 then
    embed_last_health_check = now
    local want = embed_setting("embed_model") or EMBED_DEFAULT_MODEL
    local id = embed_probe(embed_state.url or embed_target_url(), want)
    if not id then
      magi.log("engram: 임베딩 서버 연결 끊김 감지 — 자동 재기동 시도")
      embed_state = { why = "임베딩 컨테이너 응답 없음(재기동 시도)" }
      embed_start(false)
    end
  end
  embed_tick()
end

magi.on("startup", function()
  embed_lease_touch()
  embed_start(false)
end)

magi.on("user_message", function()
  embed_activity()
end)

magi.on("turn_finished", function()
  embed_activity()
end)

magi.on("shutdown", function()
  if in_test_env() then return end
  embed_close_pipe()
  local others = embed_lease_release()
  if others ~= false then return end -- 다른 컴패니언이 아직 쓰는 중(또는 임대 갱신 실패 → 안전하게 유지)
  if not flag("embed_auto_stop", true) or not embed_managed_here() then return end
  local rt = embed_setting("embed_runtime")
  if not rt then return end
  local r = magi.exec(rt, { "stop", "-t", "2", EMBED_CONTAINER }, { timeout = "20s" })
  if r and r.code == 0 then
    magi.log("engram: 연결한 컴패니언이 모두 종료되어 임베딩 컨테이너를 멈췄습니다 — " .. EMBED_CONTAINER)
  end
end)

return {
  touch = embed_lease_touch,
  connected = function()
    embed_tick()
    return embed_state.model ~= nil or user_embed_configured()
  end,
  command = function(args)
    if type(args) == "table" then args = table.concat(args, " ") end
    local sub = ((tostring(args or "")):match("^%s*(%S*)") or ""):lower()
    if sub == "" or sub == "status" then
      embed_tick()
      return embed_status()
    elseif sub == "connect" then
      embed_connect()
      return embed_status()
    elseif sub == "start" then
      embed_start(true)
      embed_tick()
      return embed_status()
    elseif sub == "reselect" then
      local rt, arch, img = embed_select_runtime(true)
      if not rt then
        return "engram: 컨테이너 런타임(docker/podman)을 찾지 못했습니다."
      end
      local done = "engram: 컨테이너 런타임 재선택 완료 — " .. rt .. " (arch=" .. arch .. ", image=" .. tostring(img) .. ")"
      -- 이름이 고정이라 이미지가 다른 컨테이너가 남아 있으면 새 이미지로 뜰 수 없다. 볼륨은 남긴다.
      local cur = magi.exec(rt, { "inspect", "--format", "{{.Config.Image}}", EMBED_CONTAINER }, { timeout = "5s" })
      local cur_img = cur and cur.code == 0 and (cur.stdout or ""):gsub("%s+", "") or ""
      if img and cur_img ~= "" and not cur_img:find(img, 1, true) then
        local rm = magi.exec(rt, { "rm", "-f", EMBED_CONTAINER }, { timeout = "20s" })
        if not rm or rm.code ~= 0 then
          return done .. "\n이미지가 다른 기존 컨테이너(" .. cur_img .. ")를 지우지 못했습니다."
        end
        embed_close_pipe()
        embed_bg = { pipe = nil, stage = nil, rt = nil, arch = nil, want = nil, url = nil }
        embed_state = { why = "이미지를 바꿔 컨테이너를 지웠습니다" }
        return done .. "\n이미지가 다른 기존 컨테이너(" .. cur_img .. ")를 지웠습니다. `/engram-embed start` 로 새로 띄웁니다."
      end
      return done
    end
    return "engram: 사용법 /engram-embed [status|connect|start|reselect]"
  end,
}
