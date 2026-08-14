// ABOUTME: Embedded browser UI for NAS library and multiroom playback control
// ABOUTME: Serves a dependency-free single page app from the Go server
package sendspin

import (
	"net/http"
)

func NewServerUIHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/" && r.URL.Path != "/ui" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(serverUIHTML))
	})
}

const serverUIHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sendspin</title>
<style>
:root{color-scheme:light dark;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;background:#f6f7f9;color:#1b1f24}
body{margin:0}
main{max-width:1120px;margin:0 auto;padding:24px;display:grid;grid-template-columns:280px 1fr;gap:20px}
h1{font-size:22px;margin:0 0 16px}
h2{font-size:15px;margin:0 0 10px}
section{background:#fff;border:1px solid #d8dee4;border-radius:8px;padding:16px}
label{display:block;font-size:12px;font-weight:600;margin:12px 0 6px}
input,select{box-sizing:border-box;width:100%;padding:9px 10px;border:1px solid #afb8c1;border-radius:6px;background:#fff;color:inherit}
button{border:1px solid #8c959f;border-radius:6px;background:#f6f8fa;color:#1f2328;padding:8px 10px;cursor:pointer}
button.primary{background:#0969da;border-color:#0969da;color:white}
button:disabled{opacity:.55;cursor:not-allowed}
.row{display:flex;gap:8px;align-items:center;flex-wrap:wrap}
.stack{display:grid;gap:10px}
.tracks{list-style:none;margin:0;padding:0;display:grid;gap:6px;max-height:70vh;overflow:auto}
.tracks button{width:100%;text-align:left;background:#fff;display:grid;grid-template-columns:44px 1fr;gap:10px;align-items:center}
.tracks button.selected{border-color:#0969da;background:#ddf4ff}
.cover{width:44px;height:44px;border-radius:4px;background:#d0d7de;object-fit:cover}
.cover.empty{display:none}
.title{font-weight:650}
.meta{font-size:12px;color:#57606a;margin-top:3px;overflow-wrap:anywhere}
.status{font-size:12px;color:#57606a;min-height:18px}
@media (prefers-color-scheme:dark){:root{background:#0d1117;color:#e6edf3}section,input,select,.tracks button{background:#161b22;border-color:#30363d}.meta,.status{color:#8b949e}button{background:#21262d;border-color:#8b949e;color:#e6edf3}.tracks button.selected{background:#0d419d}}
@media (max-width:760px){main{grid-template-columns:1fr;padding:14px}}
</style>
</head>
<body>
<main>
<section class="stack">
<h1>Sendspin</h1>
<label for="token">Bearer token</label>
<input id="token" type="password" autocomplete="current-password">
<button id="refresh">Refresh</button>
<label for="group">Group</label>
<select id="group"></select>
<div class="row">
<button id="play">Play</button>
<button id="pause">Pause</button>
</div>
<button id="playTrack">Play selected</button>
<button class="primary" id="playlist">Create playlist</button>
<div class="status" id="status"></div>
</section>
<section class="stack">
<h2>Library</h2>
<input id="query" type="search" placeholder="Search">
<ul class="tracks" id="tracks"></ul>
</section>
</main>
<script>
const state={snapshot:null,tracks:[],selected:new Set(),artwork:new Map()};
const el=id=>document.getElementById(id);
function headers(json=false){const h={};const token=el('token').value.trim();if(token)h.Authorization='Bearer '+token;if(json)h['Content-Type']='application/json';return h}
function status(text){el('status').textContent=text}
async function api(path,opts={}){const res=await fetch(path,{...opts,headers:{...headers(!!opts.body),...(opts.headers||{})}});if(!res.ok)throw new Error(await res.text());return res.json()}
async function load(){status('Loading');const [snapshot,library]=await Promise.all([api('/api/v1/snapshot'),api('/api/v1/library/tracks?query='+encodeURIComponent(el('query').value))]);state.snapshot=snapshot;state.tracks=library.tracks||[];renderGroups();renderTracks();status('Ready')}
function renderGroups(){const group=el('group');group.innerHTML='';Object.values(state.snapshot.groups||{}).sort((a,b)=>a.name.localeCompare(b.name)).forEach(g=>{const o=document.createElement('option');o.value=g.id;o.textContent=g.name||g.id;group.appendChild(o)})}
async function artworkURL(t){if(!t.artwork_url)return '';if(state.artwork.has(t.id))return state.artwork.get(t.id);const res=await fetch(t.artwork_url,{headers:headers()});if(!res.ok)return '';const url=URL.createObjectURL(await res.blob());state.artwork.set(t.id,url);return url}
function renderTracks(){const list=el('tracks');list.innerHTML='';state.tracks.forEach(t=>{const li=document.createElement('li');const b=document.createElement('button');b.className=state.selected.has(t.id)?'selected':'';b.innerHTML='<img class="cover empty" alt=""><div><div class="title"></div><div class="meta"></div></div>';b.querySelector('.title').textContent=t.title;const by=[t.artist,t.album].filter(Boolean).join(' - ');b.querySelector('.meta').textContent=(by?by+' / ':'')+t.relative_path;b.onclick=()=>{if(state.selected.has(t.id))state.selected.delete(t.id);else state.selected.add(t.id);renderTracks()};li.appendChild(b);list.appendChild(li);const img=b.querySelector('.cover');artworkURL(t).then(url=>{if(url){img.src=url;img.classList.remove('empty')}}).catch(()=>{})})}
async function control(command){const group=el('group').value;if(!group)return;await api('/api/v1/groups/'+encodeURIComponent(group)+'/control',{method:'POST',body:JSON.stringify({command})});status(command)}
async function playTrack(){const group=el('group').value;if(!group)return;const track=state.tracks.find(t=>state.selected.has(t.id));if(!track)return status('Select one track');await api('/api/v1/groups/'+encodeURIComponent(group),{method:'PATCH',body:JSON.stringify({source:{kind:'file',uri:track.uri},playback_state:'playing'})});status('Playing '+track.title)}
async function playlist(){const group=el('group').value;if(!group)return;const tracks=state.tracks.filter(t=>state.selected.has(t.id));if(!tracks.length)return status('Select tracks');await api('/api/v1/groups/'+encodeURIComponent(group),{method:'PATCH',body:JSON.stringify({playlist:{tracks:tracks.map(t=>({kind:'file',uri:t.uri})),current_index:0},playback_state:'playing'})});status('Playlist created')}
el('refresh').onclick=()=>load().catch(e=>status(e.message));
el('query').oninput=()=>load().catch(e=>status(e.message));
el('play').onclick=()=>control('play').catch(e=>status(e.message));
el('pause').onclick=()=>control('pause').catch(e=>status(e.message));
el('playTrack').onclick=()=>playTrack().catch(e=>status(e.message));
el('playlist').onclick=()=>playlist().catch(e=>status(e.message));
load().catch(e=>status(e.message));
</script>
</body>
</html>`
