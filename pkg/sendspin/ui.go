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
<link rel="icon" href="data:,">
<style>
:root{color-scheme:light dark;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;background:#f6f7f9;color:#1b1f24}
body{margin:0}
main{max-width:1120px;margin:0 auto;padding:24px;display:grid;grid-template-columns:280px 1fr;gap:20px;align-items:start}
h1{font-size:22px;margin:0 0 16px}
h2{font-size:15px;margin:0 0 10px}
section{background:#fff;border:1px solid #d8dee4;border-radius:8px;padding:16px}
label{display:block;font-size:12px;font-weight:600;margin:12px 0 6px}
input,select{box-sizing:border-box;width:100%;padding:9px 10px;border:1px solid #afb8c1;border-radius:6px;background:#fff;color:inherit}
input[type=checkbox]{width:auto}
button{border:1px solid #8c959f;border-radius:6px;background:#f6f8fa;color:#1f2328;padding:8px 10px;cursor:pointer}
button.primary{background:#0969da;border-color:#0969da;color:white}
button:disabled{opacity:.55;cursor:not-allowed}
.row{display:flex;gap:8px;align-items:center;flex-wrap:wrap}
.stack{display:grid;gap:10px}
.grid2{display:grid;grid-template-columns:1fr 1fr;gap:10px}
.tracks{list-style:none;margin:0;padding:0;display:grid;gap:6px;max-height:70vh;overflow:auto}
.tracks button{width:100%;text-align:left;background:#fff;display:grid;grid-template-columns:44px 1fr;gap:10px;align-items:center}
.tracks button.selected{border-color:#0969da;background:#ddf4ff}
.queue{list-style:none;margin:0;padding:0;display:grid;gap:5px;max-height:180px;overflow:auto;font-size:13px}
.queue li{display:flex;justify-content:space-between;gap:8px;border:1px solid #d8dee4;border-radius:6px;padding:6px 8px;background:#fff}
.queue li.current{border-color:#0969da;background:#ddf4ff}
.cover{width:44px;height:44px;border-radius:4px;background:#d0d7de;object-fit:cover}
.cover.empty{display:none}
.pager{justify-content:space-between}
.title{font-weight:650}
.meta{font-size:12px;color:#57606a;margin-top:3px;overflow-wrap:anywhere}
.status{font-size:12px;color:#57606a;min-height:18px}
.panel{border-top:1px solid #d8dee4;padding-top:12px}
.speaker{display:grid;grid-template-columns:auto 1fr;gap:8px;align-items:start;font-size:13px}
.speaker.offline{opacity:.55}
.speaker-details{display:grid;gap:4px}
.calibration{display:grid;grid-template-columns:110px auto;gap:8px;align-items:end;margin-top:4px}
.calibration input{padding:6px 8px}
.now{font-size:13px;line-height:1.45}
@media (prefers-color-scheme:dark){:root{background:#0d1117;color:#e6edf3}section,input,select,.tracks button,.queue li{background:#161b22;border-color:#30363d}.meta,.status{color:#8b949e}button{background:#21262d;border-color:#8b949e;color:#e6edf3}.tracks button.selected,.queue li.current{background:#0d419d}}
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
<div class="now" id="now"></div>
<div class="row">
<button id="play">Play</button>
<button id="pause">Pause</button>
<button id="previous">Previous</button>
<button id="next">Next</button>
</div>
<div class="row">
<button id="repeatOff">Repeat off</button>
<button id="repeatOne">Repeat one</button>
<button id="repeatAll">Repeat all</button>
<button id="shuffle">Shuffle</button>
<button id="unshuffle">Unshuffle</button>
</div>
<div class="grid2">
<div><label for="position">Seek ms</label><input id="position" type="number" min="0" step="1000"></div>
<div><label for="relative">Relative ms</label><input id="relative" type="number" step="1000" value="-10000"></div>
</div>
<div class="row">
<button id="seek">Seek</button>
<button id="seekRelative">Seek relative</button>
</div>
<button id="playTrack">Play selected</button>
<button class="primary" id="playlist">Create playlist</button>
<div class="panel stack">
<h2>Queue</h2>
<ul class="queue" id="queue"></ul>
<div class="row">
<button id="appendQueue">Append</button>
<button id="playNextQueue">Play next</button>
<button id="removeQueue">Remove</button>
<button id="moveUpQueue">Move up</button>
<button id="moveDownQueue">Move down</button>
<button id="clearQueue">Clear</button>
</div>
<label for="playlistName">Named playlist</label>
<input id="playlistName" placeholder="Playlist name">
<select id="namedPlaylists"></select>
<div class="row">
<button id="savePlaylist">Save playlist</button>
<button id="loadPlaylist">Load playlist</button>
<button id="deletePlaylist">Delete playlist</button>
</div>
</div>
<div class="panel stack">
<h2>Speakers</h2>
<div id="speakers"></div>
<div class="row">
<button id="saveMembers">Save members</button>
<button id="applyTopology">Apply topology</button>
</div>
<div class="grid2">
<div><label for="volume">Volume</label><input id="volume" type="number" min="0" max="100" value="80"></div>
<div><label for="staticDelay">Static delay ms</label><input id="staticDelay" type="number" min="0" max="5000" value="0"></div>
</div>
<div class="row">
<button id="setVolume">Set volume</button>
<button id="mute">Mute</button>
<button id="unmute">Unmute</button>
<button id="setStaticDelay">Set static delay</button>
</div>
</div>
<div class="panel stack">
<h2>DSP</h2>
<div class="grid2">
<div><label for="crossfadeMS">Crossfade ms</label><input id="crossfadeMS" type="number" min="0" max="10000" value="0"></div>
<div><label for="gainDB">Gain dB</label><input id="gainDB" type="number" min="-24" max="12" step="0.1" value="0"></div>
</div>
<label><input id="normalize" type="checkbox"> ReplayGain normalize</label>
<div class="grid2">
<div><label for="lowDB">Low dB</label><input id="lowDB" type="number" min="-12" max="12" step="0.1" value="0"></div>
<div><label for="midDB">Mid dB</label><input id="midDB" type="number" min="-12" max="12" step="0.1" value="0"></div>
<div><label for="highDB">High dB</label><input id="highDB" type="number" min="-12" max="12" step="0.1" value="0"></div>
</div>
<button id="applyDSP">Apply DSP</button>
</div>
<div class="panel stack">
<h2>Groups</h2>
<input id="newGroupId" placeholder="Group id">
<input id="newGroupName" placeholder="Group name">
<div class="row">
<button id="createGroup">Create group</button>
<button id="deleteGroup">Delete group</button>
</div>
</div>
<div class="status" id="status"></div>
</section>
<section class="stack">
<h2>Library</h2>
<input id="query" type="search" placeholder="Search">
<div class="grid2">
<div><label for="artistFilter">Artist</label><select id="artistFilter"></select></div>
<div><label for="albumFilter">Album</label><select id="albumFilter"></select></div>
</div>
<div class="row pager">
<button id="prevPage">Previous</button>
<span class="status" id="pageInfo"></span>
<button id="nextPage">Next</button>
</div>
<button id="refreshLibrary">Refresh library</button>
<ul class="tracks" id="tracks"></ul>
</section>
</main>
<script>
const state={snapshot:null,tracks:[],playlists:{},selected:new Set(),queueIndex:0,artwork:new Map(),artists:[],albums:[],offset:0,limit:100,total:0};
const el=id=>document.getElementById(id);
function headers(json=false){const h={};const token=el('token').value.trim();if(token)h.Authorization='Bearer '+token;if(json)h['Content-Type']='application/json';return h}
function status(text){el('status').textContent=text}
async function api(path,opts={}){const res=await fetch(path,{...opts,headers:{...headers(!!opts.body),...(opts.headers||{})}});if(!res.ok)throw new Error(await res.text());return res.json()}
function libraryURL(){const p=new URLSearchParams();p.set('query',el('query').value);p.set('offset',String(state.offset));p.set('limit',String(state.limit));if(el('artistFilter').value)p.set('artist',el('artistFilter').value);if(el('albumFilter').value)p.set('album',el('albumFilter').value);return '/api/v1/library/tracks?'+p.toString()}
async function load(){status('Loading');const selectedGroup=el('group').value;const [snapshot,library,playlists]=await Promise.all([api('/api/v1/snapshot'),api(libraryURL()),api('/api/v1/playlists')]);state.snapshot=snapshot;state.tracks=library.tracks||[];state.artists=library.artists||[];state.albums=library.albums||[];state.total=library.total||0;state.offset=library.offset||0;state.limit=library.limit||100;state.playlists=playlists.playlists||{};renderGroups(selectedGroup);renderNow();renderSpeakers();renderDSP();renderFacets();renderTracks();renderQueue();renderNamedPlaylists();status('Ready')}
function sortedGroups(){return Object.values(state.snapshot.groups||{}).sort((a,b)=>(a.name||a.id).localeCompare(b.name||b.id))}
function currentGroup(){const id=el('group').value;return id?(state.snapshot.groups||{})[id]:null}
function renderGroups(selected){const group=el('group');group.innerHTML='';sortedGroups().forEach(g=>{const o=document.createElement('option');o.value=g.id;o.textContent=g.name||g.id;if(g.id===selected)o.selected=true;group.appendChild(o)})}
function formatMS(ms){ms=Math.max(0,Number(ms)||0);const s=Math.floor(ms/1000);return Math.floor(s/60)+':'+String(s%60).padStart(2,'0')}
function renderNow(){const g=currentGroup();if(!g){el('now').textContent='No group selected';return}const p=g.playlist;const src=p&&p.tracks&&p.tracks[p.current_index]?p.tracks[p.current_index]:g.source;const track=state.tracks.find(t=>src&&t.uri===src.uri);const title=track?track.title:(src&&src.uri?src.uri:'No source');const repeat=p&&p.repeat?p.repeat:'off';const shuffle=!!(p&&p.shuffle);el('position').value=g.position_ms||0;if(p)state.queueIndex=Math.min(state.queueIndex,p.tracks.length-1);el('now').textContent='Now: '+title+' / '+(g.playback_state||'idle')+' / '+formatMS(g.position_ms)+' / track '+((p?p.current_index:0)+1)+' / repeat '+repeat+' / shuffle '+shuffle}
function renderDSP(){const g=currentGroup();const dsp=(g&&g.dsp)||{};const eq=dsp.eq||{};el('crossfadeMS').value=dsp.crossfade_ms||0;el('gainDB').value=dsp.gain_db||0;el('normalize').checked=!!dsp.loudness_normalization;el('lowDB').value=eq.low_db||0;el('midDB').value=eq.mid_db||0;el('highDB').value=eq.high_db||0}
function renderSpeakers(){const box=el('speakers');box.innerHTML='';const g=currentGroup();const members=new Set((g&&g.members)||[]);Object.values(state.snapshot.speakers||{}).sort((a,b)=>(a.name||a.id).localeCompare(b.name||b.id)).forEach(s=>{const row=document.createElement('div');row.className='speaker '+(s.online?'online':'offline');const cb=document.createElement('input');cb.type='checkbox';cb.value=s.id;cb.checked=members.has(s.id);cb.dataset.speakerId=s.id;const details=document.createElement('div');details.className='speaker-details';const title=document.createElement('div');title.className='title';title.textContent=(s.name||s.id)+' ('+(s.online?'online':'offline')+', '+(s.group_id||'ungrouped')+')';const meta=document.createElement('div');meta.className='meta';const commands=(s.supported_commands||[]).join(', ')||'none';meta.textContent='state '+(s.state||'unknown')+' / volume '+s.volume+' / muted '+s.muted+' / codec '+(s.codec||'unknown')+' / buffer capacity '+(s.buffer_capacity_bytes||0)+' bytes / supported commands '+commands+' / static delay '+(s.static_delay_ms||0)+' ms';const timing=document.createElement('div');timing.className='meta';timing.textContent='RTT/clock offset 尚未由 client/state 上报';details.appendChild(title);details.appendChild(meta);details.appendChild(timing);const actions=document.createElement('div');actions.className='calibration';const switchButton=document.createElement('button');switchButton.type='button';switchButton.textContent='Switch group';switchButton.disabled=!s.online;switchButton.title=s.online?'Switch to the next playing group':'Speaker is offline';switchButton.onclick=()=>switchSpeakerGroup(s.id).catch(e=>status(e.message));actions.appendChild(switchButton);details.appendChild(actions);if(s.online){const calibration=document.createElement('div');calibration.className='calibration';const wrap=document.createElement('div');const label=document.createElement('label');label.htmlFor='delay-'+s.id;label.textContent='Static delay ms';const input=document.createElement('input');input.id='delay-'+s.id;input.type='number';input.min='0';input.max='5000';input.step='1';input.value=s.static_delay_ms||0;input.dataset.delaySpeakerId=s.id;wrap.appendChild(label);wrap.appendChild(input);const apply=document.createElement('button');apply.type='button';apply.textContent='Apply calibration';apply.onclick=()=>singleSpeakerControl(s.id,{command:'set_static_delay',static_delay_ms:Number(input.value||0)}).catch(e=>status(e.message));calibration.appendChild(wrap);calibration.appendChild(apply);details.appendChild(calibration)}row.appendChild(cb);row.appendChild(details);box.appendChild(row)})}
async function artworkURL(t){if(!t.artwork_url)return '';if(state.artwork.has(t.id))return state.artwork.get(t.id);const res=await fetch(t.artwork_url,{headers:headers()});if(!res.ok)return '';const url=URL.createObjectURL(await res.blob());state.artwork.set(t.id,url);return url}
function renderTracks(){const list=el('tracks');list.innerHTML='';state.tracks.forEach(t=>{const li=document.createElement('li');const b=document.createElement('button');b.className=state.selected.has(t.id)?'selected':'';b.innerHTML='<img class="cover empty" alt=""><div><div class="title"></div><div class="meta"></div></div>';b.querySelector('.title').textContent=t.title;const by=[t.artist,t.album].filter(Boolean).join(' - ');b.querySelector('.meta').textContent=(by?by+' / ':'')+t.relative_path;b.onclick=()=>{if(state.selected.has(t.id))state.selected.delete(t.id);else state.selected.add(t.id);renderTracks()};li.appendChild(b);list.appendChild(li);const img=b.querySelector('.cover');artworkURL(t).then(url=>{if(url){img.src=url;img.classList.remove('empty')}}).catch(()=>{})})}
function renderFacets(){fillFacet('artistFilter',state.artists);fillFacet('albumFilter',state.albums);const start=state.total?state.offset+1:0;const end=Math.min(state.total,state.offset+state.tracks.length);el('pageInfo').textContent=start+'-'+end+' of '+state.total;el('prevPage').disabled=state.offset<=0;el('nextPage').disabled=state.offset+state.limit>=state.total}
function fillFacet(id,values){const select=el(id);const selected=select.value;select.innerHTML='';const any=document.createElement('option');any.value='';any.textContent='All';select.appendChild(any);values.forEach(v=>{const o=document.createElement('option');o.value=v;o.textContent=v;if(v===selected)o.selected=true;select.appendChild(o)})}
function renderQueue(){const list=el('queue');list.innerHTML='';const g=currentGroup();const p=g&&g.playlist;if(!p||!p.tracks||!p.tracks.length){const li=document.createElement('li');li.textContent='Queue empty';list.appendChild(li);return}p.tracks.forEach((src,i)=>{const track=state.tracks.find(t=>t.uri===src.uri);const li=document.createElement('li');li.className=i===p.current_index?'current':'';li.onclick=()=>{state.queueIndex=i;renderQueue()};li.innerHTML='<span></span><strong></strong>';li.querySelector('span').textContent=(i+1)+'. '+(track?track.title:src.uri);li.querySelector('strong').textContent=i===state.queueIndex?'selected':'';list.appendChild(li)})}
function renderNamedPlaylists(){const select=el('namedPlaylists');const selected=select.value;select.innerHTML='';Object.keys(state.playlists).sort().forEach(name=>{const o=document.createElement('option');o.value=name;o.textContent=name;if(name===selected)o.selected=true;select.appendChild(o)})}
async function control(command,value){const group=el('group').value;if(!group)return;const body={command};if(value!==undefined){if(command==='volume')body.volume=value;else if(command==='volume_relative')body.volume_relative=value;else body.position_ms=value}await api('/api/v1/groups/'+encodeURIComponent(group)+'/control',{method:'POST',body:JSON.stringify(body)});status(command);await load()}
async function speakerControl(body){const group=el('group').value;if(!group)return;await api('/api/v1/groups/'+encodeURIComponent(group)+'/speaker-control',{method:'POST',body:JSON.stringify(body)});status(body.command);await load()}
async function singleSpeakerControl(speakerID,body){await api('/api/v1/speakers/'+encodeURIComponent(speakerID)+'/control',{method:'POST',body:JSON.stringify(body)});status(body.command+' '+speakerID);await load()}
async function switchSpeakerGroup(speakerID){await api('/api/v1/speakers/'+encodeURIComponent(speakerID)+'/switch-group',{method:'POST',body:'{}'});status('Switched group for '+speakerID);await load()}
async function saveMembers(){const group=el('group').value;if(!group)return;const members=[...document.querySelectorAll('[data-speaker-id]:checked')].map(i=>i.value);await api('/api/v1/groups/'+encodeURIComponent(group)+'/members',{method:'PUT',body:JSON.stringify({members})});status('Members saved');await load()}
async function applyTopology(){const group=el('group').value;if(!group)return;const selected=new Set([...document.querySelectorAll('[data-speaker-id]:checked')].map(i=>i.value));const topology={};sortedGroups().forEach(g=>{topology[g.id]=(g.members||[]).filter(id=>g.id===group?selected.has(id):!selected.has(id))});topology[group]=[...selected];await api('/api/v1/topology',{method:'PUT',body:JSON.stringify({topology})});status('Topology saved');await load()}
async function createGroup(){const id=el('newGroupId').value.trim();if(!id)return status('Group id required');await api('/api/v1/groups',{method:'POST',body:JSON.stringify({id,name:el('newGroupName').value.trim()})});status('Group created');await load()}
async function deleteGroup(){const group=el('group').value;if(!group)return;await api('/api/v1/groups/'+encodeURIComponent(group),{method:'DELETE'});status('Group deleted');await load()}
async function playTrack(){const group=el('group').value;if(!group)return;const track=state.tracks.find(t=>state.selected.has(t.id));if(!track)return status('Select one track');await api('/api/v1/groups/'+encodeURIComponent(group),{method:'PATCH',body:JSON.stringify({source:{kind:'file',uri:track.uri},playback_state:'playing'})});status('Playing '+track.title)}
async function applyDSP(){const group=el('group').value;if(!group)return;await api('/api/v1/groups/'+encodeURIComponent(group),{method:'PATCH',body:JSON.stringify({dsp:{crossfade_ms:Number(el('crossfadeMS').value||0),gain_db:Number(el('gainDB').value||0),loudness_normalization:el('normalize').checked,eq:{low_db:Number(el('lowDB').value||0),mid_db:Number(el('midDB').value||0),high_db:Number(el('highDB').value||0)}}})});status('DSP applied');await load()}
async function playlist(){const group=el('group').value;if(!group)return;const tracks=state.tracks.filter(t=>state.selected.has(t.id));if(!tracks.length)return status('Select tracks');await api('/api/v1/groups/'+encodeURIComponent(group),{method:'PATCH',body:JSON.stringify({playlist:{tracks:tracks.map(t=>({kind:'file',uri:t.uri})),current_index:0,repeat:'off',shuffle:false},playback_state:'playing'})});status('Playlist created');await load()}
function selectedTrackSpecs(){return state.tracks.filter(t=>state.selected.has(t.id)).map(t=>({kind:'file',uri:t.uri}))}
async function queue(command,extra={}){const group=el('group').value;if(!group)return;await api('/api/v1/groups/'+encodeURIComponent(group)+'/queue',{method:'POST',body:JSON.stringify({command,...extra})});status(command);await load()}
async function appendQueue(){const tracks=selectedTrackSpecs();if(!tracks.length)return status('Select tracks');await queue('append',{tracks})}
async function playNextQueue(){const tracks=selectedTrackSpecs();if(!tracks.length)return status('Select tracks');await queue('play_next',{tracks})}
async function removeQueue(){await queue('remove',{index:state.queueIndex})}
async function moveQueue(delta){const g=currentGroup();const p=g&&g.playlist;if(!p||!p.tracks||!p.tracks.length)return status('Queue empty');const to=state.queueIndex+delta;if(to<0||to>=p.tracks.length)return;await queue('move',{from_index:state.queueIndex,to_index:to});state.queueIndex=to}
async function clearQueue(){await queue('clear')}
async function savePlaylist(){let tracks=selectedTrackSpecs();const g=currentGroup();const current=g&&g.playlist;const name=el('playlistName').value.trim()||el('namedPlaylists').value;if(!name)return status('Playlist name required');const body=tracks.length?{tracks,current_index:0,repeat:'off',shuffle:false}:current;if(!body||!body.tracks||!body.tracks.length)return status('Select tracks or use a queued group');await api('/api/v1/playlists/'+encodeURIComponent(name),{method:'PUT',body:JSON.stringify(body)});status('Playlist saved');await load()}
async function loadPlaylist(){const group=el('group').value;const name=el('namedPlaylists').value;if(!group||!name)return;const playlist=state.playlists[name];await api('/api/v1/groups/'+encodeURIComponent(group),{method:'PATCH',body:JSON.stringify({playlist,playback_state:'playing'})});status('Playlist loaded');await load()}
async function deletePlaylist(){const name=el('namedPlaylists').value;if(!name)return;await api('/api/v1/playlists/'+encodeURIComponent(name),{method:'DELETE'});status('Playlist deleted');await load()}
async function refreshLibrary(){await api('/api/v1/library/refresh',{method:'POST',body:JSON.stringify({})});state.offset=0;status('Library refreshed');await load()}
el('refresh').onclick=()=>load().catch(e=>status(e.message));
el('query').oninput=()=>{state.offset=0;load().catch(e=>status(e.message))};
el('artistFilter').onchange=()=>{state.offset=0;load().catch(e=>status(e.message))};
el('albumFilter').onchange=()=>{state.offset=0;load().catch(e=>status(e.message))};
el('prevPage').onclick=()=>{state.offset=Math.max(0,state.offset-state.limit);load().catch(e=>status(e.message))};
el('nextPage').onclick=()=>{state.offset=state.offset+state.limit;load().catch(e=>status(e.message))};
el('refreshLibrary').onclick=()=>refreshLibrary().catch(e=>status(e.message));
el('group').onchange=()=>{renderNow();renderSpeakers();renderDSP();renderQueue()};
el('play').onclick=()=>control('play').catch(e=>status(e.message));
el('pause').onclick=()=>control('pause').catch(e=>status(e.message));
el('previous').onclick=()=>control('previous').catch(e=>status(e.message));
el('next').onclick=()=>control('next').catch(e=>status(e.message));
el('repeatOff').onclick=()=>control('repeat_off').catch(e=>status(e.message));
el('repeatOne').onclick=()=>control('repeat_one').catch(e=>status(e.message));
el('repeatAll').onclick=()=>control('repeat_all').catch(e=>status(e.message));
el('shuffle').onclick=()=>control('shuffle').catch(e=>status(e.message));
el('unshuffle').onclick=()=>control('unshuffle').catch(e=>status(e.message));
el('seek').onclick=()=>control('seek',Number(el('position').value||0)).catch(e=>status(e.message));
el('seekRelative').onclick=()=>control('seek_relative',Number(el('relative').value||0)).catch(e=>status(e.message));
el('playTrack').onclick=()=>playTrack().catch(e=>status(e.message));
el('playlist').onclick=()=>playlist().catch(e=>status(e.message));
el('appendQueue').onclick=()=>appendQueue().catch(e=>status(e.message));
el('playNextQueue').onclick=()=>playNextQueue().catch(e=>status(e.message));
el('removeQueue').onclick=()=>removeQueue().catch(e=>status(e.message));
el('moveUpQueue').onclick=()=>moveQueue(-1).catch(e=>status(e.message));
el('moveDownQueue').onclick=()=>moveQueue(1).catch(e=>status(e.message));
el('clearQueue').onclick=()=>clearQueue().catch(e=>status(e.message));
el('savePlaylist').onclick=()=>savePlaylist().catch(e=>status(e.message));
el('loadPlaylist').onclick=()=>loadPlaylist().catch(e=>status(e.message));
el('deletePlaylist').onclick=()=>deletePlaylist().catch(e=>status(e.message));
el('saveMembers').onclick=()=>saveMembers().catch(e=>status(e.message));
el('applyTopology').onclick=()=>applyTopology().catch(e=>status(e.message));
el('createGroup').onclick=()=>createGroup().catch(e=>status(e.message));
el('deleteGroup').onclick=()=>deleteGroup().catch(e=>status(e.message));
el('setVolume').onclick=()=>control('volume',Number(el('volume').value||0)).catch(e=>status(e.message));
el('mute').onclick=()=>control('mute').catch(e=>status(e.message));
el('unmute').onclick=()=>control('unmute').catch(e=>status(e.message));
el('setStaticDelay').onclick=()=>speakerControl({command:'set_static_delay',static_delay_ms:Number(el('staticDelay').value||0)}).catch(e=>status(e.message));
el('applyDSP').onclick=()=>applyDSP().catch(e=>status(e.message));
load().catch(e=>status(e.message));
</script>
</body>
</html>`
