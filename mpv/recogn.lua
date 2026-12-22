local mp = require "mp"
local msg = require "mp.msg"
local options = require "mp.options"
local utils = require "mp.utils"

local opts = {
	server = "http://127.0.0.1:8080",
	repo = "",
	api_key = "",
	share_url = "",
	curl = "curl",
	timeout = 30,
	hotkey = "Alt+r",
}
options.read_options(opts, "recogn")

local overlay = mp.create_osd_overlay("ass-events")
local current = nil
local generation = 0

local KNOWN = "C8E038"
local UNKNOWN = "3FB5F5"
local BACKGROUND = "120E0B"
local PENDING = "FF8C5B"

local function trim(s)
	return (tostring(s or ""):gsub("^%s+", ""):gsub("%s+$", ""))
end

local function notify(text)
	mp.osd_message("recogn: " .. text, 4)
end

local function abort_task(task)
	if task then
		mp.abort_async_command(task)
	end
end

local function cleanup_files(scan)
	if scan.filename then
		os.remove(scan.filename)
	end
	if scan.curl_config then
		os.remove(scan.curl_config)
	end
end

local function clear_overlay()
	overlay.data = ""
	overlay:update()
end

local function invalidate(show_message)
	generation = generation + 1
	local scan = current
	current = nil
	if scan then
		abort_task(scan.screenshot_task)
		abort_task(scan.request_task)
		cleanup_files(scan)
	end
	clear_overlay()
	if show_message then
		notify("cleared")
	end
end

local function is_current(scan)
	return current == scan and scan.generation == generation
end

local function fail(scan, text)
	if not is_current(scan) then
		return
	end
	current = nil
	cleanup_files(scan)
	clear_overlay()
	msg.error(text)
	notify(text)
end

local function ass_escape(text)
	local escaped = tostring(text or ""):gsub("\\", "\\\\"):gsub("{", "\\{"):gsub("}", "\\}"):gsub("\r?\n", "\\N")
	return escaped
end

local function rect(x, y, w, h, color, alpha)
	return string.format(
		"{\\an7\\pos(0,0)\\p1\\bord0\\shad0\\1c&H%s&\\1a&H%s&}m %.2f %.2f l %.2f %.2f %.2f %.2f %.2f %.2f %.2f %.2f{\\p0}\n",
		color, alpha or "00", x, y, x + w, y, x + w, y + h, x, y + h, x, y
	)
end

local function text(x, y, value, size, color)
	return string.format(
		"{\\an7\\pos(%.2f,%.2f)\\p0\\fs%d\\bord1\\shad0\\1c&H%s&\\3c&H%s&}%s\n",
		x, y, size, color, BACKGROUND, ass_escape(value)
	)
end

local function summary(scan, width)
	local value
	local color = KNOWN
	if not scan.faces then
		value = "recognizing…"
		color = PENDING
	else
		local known = 0
		for _, face in ipairs(scan.faces) do
			if face.name ~= "" and face.name ~= "unknown" then
				known = known + 1
			end
		end
		if #scan.faces == 0 then
			value = "no faces detected"
			color = UNKNOWN
		else
			value = string.format("%d face%s · %d known", #scan.faces, #scan.faces == 1 and "" or "s", known)
		end
	end
	value = value .. "  ·  " .. (opts.hotkey ~= "" and opts.hotkey or "toggle") .. " to clear"
	local size = math.max(12, math.floor(width / 55))
	local box_width = math.min(width - 24, #value * size * 0.58 + 16)
	return rect(12, 12, box_width, size + 12, BACKGROUND, "18")
		.. text(20, 18, value, size, color)
end

local function redraw()
	if not current then
		return
	end
	local scan = current
	local osd = mp.get_property_native("osd-dimensions")
	if not osd or not osd.w or not osd.h or osd.w <= 0 or osd.h <= 0 then
		clear_overlay()
		return
	end

	overlay.res_x = osd.w
	overlay.res_y = osd.h
	local data = summary(scan, osd.w)
	if scan.faces and scan.capture_w and scan.capture_h then
		local left = osd.ml or 0
		local top = osd.mt or 0
		local video_w = osd.w - left - (osd.mr or 0)
		local video_h = osd.h - top - (osd.mb or 0)
		local scale_x = video_w / scan.capture_w
		local scale_y = video_h / scan.capture_h
		local font_size = math.max(12, math.floor(osd.h / 42))
		local line = math.max(2, osd.h / 360)

		for i, face in ipairs(scan.faces) do
			local b = face.bbox
			local x = left + b[1] * scale_x
			local y = top + b[2] * scale_y
			local w = math.max(2, b[3] * scale_x)
			local h = math.max(2, b[4] * scale_y)
			local color = face.name ~= "" and face.name ~= "unknown" and KNOWN or UNKNOWN
			local arm = math.max(10, math.min(w, h) * 0.22)

			data = data
				.. rect(x, y, arm, line, color) .. rect(x, y, line, arm, color)
				.. rect(x + w - arm, y, arm, line, color) .. rect(x + w - line, y, line, arm, color)
				.. rect(x, y + h - line, arm, line, color) .. rect(x, y + h - arm, line, arm, color)
				.. rect(x + w - arm, y + h - line, arm, line, color)
				.. rect(x + w - line, y + h - arm, line, arm, color)

			local name = face.name ~= "" and face.name or "unknown"
			local label = string.format("%02d · %s %d%%", i, name, math.floor(face.confidence * 100 + 0.5))
			local label_w = #label * font_size * 0.58 + 12
			local label_y = y - font_size - 12
			if label_y < 0 then
				label_y = y + h
			end
			data = data .. rect(x, label_y, label_w, font_size + 10, BACKGROUND, "18")
				.. text(x + 6, label_y + 5, label, font_size, color)
		end
	end
	overlay.data = data
	overlay:update()
end

local function url_encode(value)
	return tostring(value):gsub("([^%w%-%._~])", function(c)
		return string.format("%%%02X", string.byte(c))
	end)
end

local function credential()
	local server = trim(opts.server):gsub("/+$", "")
	if not server:match("^https?://") then
		return nil, "server must be an http(s) URL"
	end
	local api_key = trim(opts.api_key):gsub("^[Bb]earer%s+", "")
	if api_key ~= "" then
		local repo = trim(opts.repo)
		if repo == "" then
			return nil, "set repo in script-opts/recogn.conf"
		end
		return {
			url = server .. "/api/recognize?repo=" .. url_encode(repo),
			header = "Authorization: Bearer " .. api_key,
		}
	end

	local share = trim(opts.share_url):gsub("[?#].*$", "")
	local repo, token = share:match("/share/([^/?#]+)/([^/?#]+)/?$")
	if not repo then
		repo, token = share:match("^([^/?#]+)/([^/?#]+)/?$")
	end
	if repo and token then
		return {
			url = server .. "/api/recognize?repo=" .. url_encode(repo),
			header = "X-Share-Token: " .. repo .. "/" .. token,
		}
	end
	return nil, "set api_key + repo, or share_url, in script-opts/recogn.conf"
end

local function response_body(stdout)
	local body, status = tostring(stdout or ""):match("^(.-)\nRECOGN_HTTP_STATUS:(%d+)%s*$")
	return body, tonumber(status)
end

local function parse_faces(body)
	local data = utils.parse_json(body)
	if not data or type(data.faces) ~= "table" then
		return nil, "server returned an unexpected response"
	end
	for _, face in ipairs(data.faces) do
		if type(face) ~= "table" or type(face.bbox) ~= "table" or #face.bbox ~= 4 then
			return nil, "server returned an invalid face box"
		end
		for i = 1, 4 do
			if type(face.bbox[i]) ~= "number" then
				return nil, "server returned an invalid face box"
			end
		end
		face.name = tostring(face.name or "unknown")
		face.confidence = tonumber(face.confidence) or 0
	end
	return data.faces
end

local function handle_response(scan, success, result, command_error)
	cleanup_files(scan)
	if not is_current(scan) then
		return
	end
	scan.request_task = nil
	if not success then
		fail(scan, "curl failed: " .. tostring(command_error or "unknown error"))
		return
	end
	if not result or result.status ~= 0 then
		local detail = result and trim(result.stderr) or "process failed"
		fail(scan, "request failed: " .. detail:sub(1, 180))
		return
	end

	local body, status = response_body(result.stdout)
	if not status then
		fail(scan, "could not read the server response")
		return
	end
	if status ~= 200 then
		local detail = body
		local parsed = utils.parse_json(body or "")
		if parsed and parsed.error then
			detail = parsed.error
		end
		fail(scan, string.format("HTTP %d: %s", status, trim(detail):sub(1, 180)))
		return
	end
	local faces, parse_error = parse_faces(body)
	if not faces then
		fail(scan, parse_error)
		return
	end
	scan.faces = faces
	redraw()
end

local function start_request(scan)
	local cred, cred_error = credential()
	if not cred then
		fail(scan, cred_error)
		return
	end
	if cred.header:find('"', 1, true) or cred.header:find("\\", 1, true)
		or cred.header:find("\r", 1, true) or cred.header:find("\n", 1, true) then
		fail(scan, "credential contains unsupported characters")
		return
	end
	local config_path = os.tmpname()
	os.remove(config_path)
	scan.curl_config = config_path .. ".conf"
	local config, open_error = io.open(scan.curl_config, "w")
	if not config then
		fail(scan, "could not create curl configuration: " .. tostring(open_error))
		return
	end
	local written, write_error = config:write('header = "' .. cred.header .. '"\n')
	local closed, close_error = config:close()
	if not written or not closed then
		fail(scan, "could not write curl configuration: " .. tostring(write_error or close_error))
		return
	end
	local args = {
		opts.curl,
		"--silent", "--show-error",
		"--connect-timeout", tostring(math.min(5, opts.timeout)),
		"--max-time", tostring(opts.timeout),
		"--request", "POST",
		"--config", scan.curl_config,
		"--header", "Content-Type: image/jpeg",
		"--data-binary", "@" .. scan.filename,
		"--write-out", "\nRECOGN_HTTP_STATUS:%{http_code}",
		cred.url,
	}
	scan.request_task = mp.command_native_async({
		_name = "subprocess",
		args = args,
		playback_only = false,
		capture_stdout = true,
		capture_stderr = true,
		capture_size = 16 * 1024 * 1024,
	}, function(success, result, command_error)
		handle_response(scan, success, result, command_error)
	end)
end

local function screenshot_done(scan, success, result, command_error)
	scan.screenshot_task = nil
	if not is_current(scan) then
		cleanup_files(scan)
		return
	end
	if not success then
		cleanup_files(scan)
		fail(scan, "screenshot failed: " .. tostring(command_error or "unknown error"))
		return
	end
	start_request(scan)
end

local function scan_frame()
	if current then
		invalidate(true)
		return
	end
	local video = mp.get_property_native("video-out-params")
	if not video or not video.dw or not video.dh or video.dw <= 0 or video.dh <= 0 then
		notify("no video frame available")
		return
	end

	local filename = os.tmpname()
	os.remove(filename)
	filename = filename .. ".jpg"
	os.remove(filename)
	generation = generation + 1
	local scan = {
		generation = generation,
		filename = filename,
		capture_w = video.dw,
		capture_h = video.dh,
		faces = nil,
	}
	current = scan
	redraw()
	scan.screenshot_task = mp.command_native_async({
		_name = "screenshot-to-file",
		filename = filename,
		flags = "video",
	}, function(success, result, command_error)
		screenshot_done(scan, success, result, command_error)
	end)
end

local function geometry_changed()
	if not current then
		return
	end
	local video = mp.get_property_native("video-out-params")
	if video and video.dw and video.dh
		and (video.dw ~= current.capture_w or video.dh ~= current.capture_h) then
		invalidate(false)
		return
	end
	redraw()
end

mp.observe_property("osd-dimensions", "native", redraw)
mp.observe_property("video-out-params", "native", geometry_changed)
mp.register_event("start-file", function() invalidate(false) end)
mp.register_event("seek", function() invalidate(false) end)
mp.register_event("shutdown", function() invalidate(false) end)
mp.register_script_message("recogn-toggle", scan_frame)
mp.register_script_message("recogn-clear", function() invalidate(true) end)
if opts.hotkey ~= "" then
	mp.add_key_binding(opts.hotkey, "recogn-toggle-key", scan_frame)
end
