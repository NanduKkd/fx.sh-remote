import { useEffect, useRef, useState } from 'react'
import { marked } from 'marked'

marked.setOptions({ breaks: true })

async function api(path, opts) {
  const res = await fetch(path, opts)
  if (!res.ok) throw new Error(`${res.status} ${await res.text()}`)
  return res.json()
}

function relTime(ms) {
  const d = Date.now() - ms
  if (d < 60e3) return 'just now'
  if (d < 3600e3) return `${Math.floor(d / 60e3)}m ago`
  if (d < 86400e3) return `${Math.floor(d / 3600e3)}h ago`
  return `${Math.floor(d / 86400e3)}d ago`
}

export default function App() {
  const [messages, setMessages] = useState([])
  const [status, setStatus] = useState('')
  const [busy, setBusy] = useState(false)
  const [sessions, setSessions] = useState([])
  const [projects, setProjects] = useState([])
  const [workspace, setWorkspace] = useState('')
  const [showNewProject, setShowNewProject] = useState(false)
  const [newName, setNewName] = useState('')
  const [newRoot, setNewRoot] = useState('')
  const [models, setModels] = useState([])
  const [model, setModel] = useState('')
  const [resumeID, setResumeID] = useState(null)
  const [error, setError] = useState('')
  const [input, setInput] = useState('')
  const [sidebarOpen, setSidebarOpen] = useState(false)
  const streamRef = useRef(null)
  const bottomRef = useRef(null)
  const resumeRef = useRef(null)
  function adoptResume(id) {
    resumeRef.current = id
    setResumeID(id)
  }

  useEffect(() => {
    refreshSessions()
    refreshProjects()
    api('/api/models').then((d) => {
      setModels(d.models || [])
      setModel(d.selected || '')
    }).catch(() => {})
  }, [])

  async function refreshProjects() {
    try {
      const d = await api('/api/projects')
      setProjects(d.projects || [])
      setWorkspace(d.workspace || '')
    } catch { /* server may be older */ }
  }

  async function selectProject(p) {
    if (p.active || busy) return
    stopIfBusy()
    try {
      await api('/api/projects/select', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ path: p.path }),
      })
      adoptResume(null)
      setMessages([])
      setError('')
      setStatus('')
      await refreshProjects()
      refreshSessions()
      setSidebarOpen(false)
    } catch (e) { setError(e.message) }
  }

  async function createProject(e) {
    e.preventDefault()
    const name = newName.trim()
    if (!name) return
    try {
      await api('/api/projects', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ name, root: newRoot.trim() || undefined }),
      })
      setShowNewProject(false)
      setNewName('')
      setNewRoot('')
      adoptResume(null)
      setMessages([])
      setError('')
      setStatus('')
      await refreshProjects()
      refreshSessions()
      setSidebarOpen(false)
    } catch (err) { setError(err.message) }
  }

  useEffect(() => {
    bottomRef.current?.scrollIntoView({ behavior: 'smooth' })
  }, [messages, status])

  async function refreshSessions() {
    try {
      const d = await api('/api/sessions')
      setSessions(d.sessions || [])
    } catch { /* fx may have no sessions yet */ }
  }

  function updateLast(fn) {
    setMessages((prev) => {
      const next = [...prev]
      if (next.length && next[next.length - 1].role === 'assistant') {
        next[next.length - 1] = fn(next[next.length - 1])
      }
      return next
    })
  }

  async function send(promptOverride) {
    const prompt = (promptOverride ?? input).trim()
    if (!prompt || busy) return
    setError('')
    setInput('')
    setStatus('')
    setBusy(true)
    setMessages((prev) => [
      ...prev,
      { role: 'user', content: prompt },
      { role: 'assistant', parts: [] },
    ])

    const ctrl = new AbortController()
    streamRef.current = ctrl
    try {
      const res = await fetch('/api/chat', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ prompt, resume_id: resumeID || undefined }),
        signal: ctrl.signal,
      })
      if (!res.ok || !res.body) throw new Error(`chat failed: ${res.status}`)
      const reader = res.body.getReader()
      const dec = new TextDecoder()
      let buf = ''
      for (;;) {
        const { value, done } = await reader.read()
        if (done) break
        buf += dec.decode(value, { stream: true })
        const lines = buf.split('\n')
        buf = lines.pop()
        for (const line of lines) {
          if (!line.startsWith('data:')) continue
          let ev
          try { ev = JSON.parse(line.slice(5)) } catch { continue }
          if (ev.type === 'delta') {
            updateLast((m) => {
              const parts = [...(m.parts || [])]
              const last = parts[parts.length - 1]
              if (last && last.type === 'text') parts[parts.length - 1] = { ...last, text: last.text + ev.text }
              else parts.push({ type: 'text', text: ev.text })
              return { ...m, parts }
            })
          } else if (ev.type === 'tool_start') {
            updateLast((m) => {
              const parts = [...(m.parts || [])]
              const i = parts.findIndex((p) => p.type === 'tool' && p.id === ev.tool_id)
              const chip = { type: 'tool', id: ev.tool_id, name: ev.tool_name || 'tool', args: ev.args || '', status: 'running', output: '' }
              if (i === -1) parts.push(chip)
              else parts[i] = { ...parts[i], ...chip }
              return { ...m, parts }
            })
            setStatus(`${ev.tool_name || 'tool'}…`)
          } else if (ev.type === 'tool_end') {
            updateLast((m) => ({
              ...m,
              parts: (m.parts || []).map((p) =>
                p.type === 'tool' && p.id === ev.tool_id
                  ? { ...p, status: ev.status === 'error' ? 'error' : 'done', output: ev.output || '', args: ev.args || p.args }
                  : p,
              ),
            }))
            setStatus('')
          } else if (ev.type === 'session' && ev.session_id) {
            adoptResume(ev.session_id)
          } else if (ev.type === 'error') {
            setError(ev.error)
          } else if (ev.type === 'done' && ev.exit_code !== 0) {
            setError(`fx exited with code ${ev.exit_code}`)
          }
        }
      }
    } catch (e) {
      if (e.name !== 'AbortError') setError(e.message)
    } finally {
      setBusy(false)
      setStatus('')
      streamRef.current = null
      refreshSessions()
    }
  }

  function stop() {
    fetch('/api/cancel', { method: 'POST' })
    streamRef.current?.abort()
  }

  function newChat() {
    stopIfBusy()
    adoptResume(null)
    setMessages([])
    setError('')
    setStatus('')
    setSidebarOpen(false)
  }

  function continueSession(s) {
    stopIfBusy()
    adoptResume(s.id)
    setError('')
    setStatus('')
    setMessages([])
    refreshSessions()
    setSidebarOpen(false)
    api(`/api/session/${encodeURIComponent(s.id)}`)
      .then((d) => {
        if (d.error) throw new Error(d.error)
        const msgs = []
        for (const h of d.history || []) {
          const u = h.user?.text?.trim()
          if (u) msgs.push({ role: 'user', content: u })
          const parts = []
          for (const step of h.execution?.tool_steps || []) {
            const pre = (step.assistant || '').trim()
            if (pre) parts.push({ type: 'text', text: pre })
            const results = new Map((step.tool_results || []).map((r) => [r.tool_call_id, r]))
            for (const c of step.tool_calls || []) {
              const r = results.get(c.id)
              let args = c.arguments_json || ''
              try { args = JSON.stringify(JSON.parse(args)) } catch { /* keep raw */ }
              parts.push({
                type: 'tool',
                id: c.id,
                name: c.name || r?.tool_name || 'tool',
                args,
                status: r ? (r.status === 'success' ? 'done' : 'error') : 'done',
                output: r ? String(r.output || '').slice(0, 400) : '',
              })
            }
          }
          const a = (h.assistant || '').trim()
          const lastText = parts.length && parts[parts.length - 1].type === 'text' ? parts[parts.length - 1].text.trim() : null
          if (a && a !== lastText) parts.push({ type: 'text', text: a })
          if (parts.length) msgs.push({ role: 'assistant', parts })
        }
        setMessages((prev) =>
          prev.length ? prev : msgs.length
            ? msgs
            : [{ role: 'assistant', parts: [{ type: 'text', text: `*Session **${s.title}** has no messages yet.*` }] }],
        )
      })
      .catch((e) => setError(`could not load session: ${e.message}`))
  }

  function stopIfBusy() {
    if (busy) { fetch('/api/cancel', { method: 'POST' }); streamRef.current?.abort(); setBusy(false) }
  }

  function pickModel(m) {
    setModel(m)
    api('/api/settings', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ model: m }),
    }).catch((e) => setError(e.message))
  }

  return (
    <div className={`app ${sidebarOpen ? 'sidebar-open' : ''}`}>
      <aside className="sidebar">
        <div className="brand">fx-caller</div>
        <button className="new-chat" onClick={newChat}>+ New chat</button>
        <div className="section">Projects</div>
        <ul className="projects">
          {projects.map((p) => (
            <li key={p.path}
                className={p.active ? 'active' : ''}
                onClick={() => selectProject(p)}
                title={p.path}>
              <span className="title">{p.name}</span>
              {p.missing && <span className="time" title="folder not found on disk">missing</span>}
            </li>
          ))}
          {!projects.length && <li className="empty" title={workspace}>{workspace || 'No projects yet'}</li>}
        </ul>
        <div className="new-project">
          {!showNewProject
            ? <button className="chip" onClick={() => setShowNewProject(true)}>+ New project</button>
            : (
              <form onSubmit={createProject}>
                <input autoFocus placeholder="project name" value={newName}
                       onChange={(e) => setNewName(e.target.value)} />
                <input placeholder={`root folder (default ~/projects)`} value={newRoot}
                       onChange={(e) => setNewRoot(e.target.value)} />
                <div className="row">
                  <button type="submit" disabled={!newName.trim()}>Create</button>
                  <button type="button" className="muted" onClick={() => { setShowNewProject(false); setNewName(''); setNewRoot('') }}>Cancel</button>
                </div>
              </form>
            )}
        </div>
        <div className="section">Sessions</div>
        <ul className="sessions">
          {sessions.map((s) => (
            <li key={s.id}
                className={s.id === resumeID ? 'active' : ''}
                onClick={() => continueSession(s)}
                title={s.preview}>
              <span className="title">{s.title}</span>
              <span className="time">{relTime(s.updated_at_ms)}</span>
            </li>
          ))}
          {!sessions.length && <li className="empty">No saved sessions yet</li>}
        </ul>
        <div className="foot">
          <select value={model} onChange={(e) => pickModel(e.target.value)} disabled={busy}>
            {model && !models.includes(model) && <option value={model}>{model}</option>}
            {models.map((m) => <option key={m} value={m}>{m}</option>)}
          </select>
        </div>
      </aside>
      {sidebarOpen && <div className="backdrop" onClick={() => setSidebarOpen(false)} />}

      <main className="main">
        <header className="topbar">
          <button className="menu" aria-label="Toggle sidebar" onClick={() => setSidebarOpen((o) => !o)}>☰</button>
          <span className="mode">{busy ? 'agent working…' : resumeID ? `continuing ${resumeID.slice(-8)}` : workspace ? `project: ${workspace.split('/').pop()}` : 'new conversation'}</span>
          <span className={`dot ${busy ? 'busy' : ''}`} />
        </header>

        <div className="messages">
          {!messages.length && (
            <div className="welcome">
              <h2>fx-caller</h2>
              <p>A web surface for the <code>fx</code> coding agent, running on OpenCode Zen.</p>
              <p className="hint">Try: <button className="chip" onClick={() => send('List the files in this workspace and summarize what this project is.')}>explore the workspace</button></p>
            </div>
          )}
          {messages.map((m, i) =>
            m.role === 'user'
              ? <div key={i} className="msg user">{m.content}</div>
              : (
                <div key={i} className="msg assistant">
                  {(m.parts || []).map((p, j) =>
                    p.type === 'text'
                      ? <div key={j} className="markdown" dangerouslySetInnerHTML={{ __html: marked.parse(p.text) }} />
                      : (
                        <details key={j} className={`tool-chip ${p.status}`}>
                          <summary>
                            {p.status === 'running'
                              ? <span className="pulse" />
                              : <span className={`tick ${p.status}`}>{p.status === 'error' ? '✗' : '✓'}</span>}
                            <code>{p.name}</code>
                          </summary>
                          {(p.args || p.output) && (
                            <pre>{p.args}{p.output ? `${p.args ? '\n' : ''}${p.output}` : ''}</pre>
                          )}
                        </details>
                      ),
                  )}
                </div>
              ),
          )}
          {status && <div className="ticker"><span className="pulse" /> {status}</div>}
          {error && <div className="chat-error">{error}</div>}
          <div ref={bottomRef} />
        </div>

        <footer className="composer">
          <textarea
            value={input}
            placeholder={busy ? 'working… (you can queue a message after)' : 'Ask fx to do something…'}
            onChange={(e) => setInput(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); send() }
            }}
            rows={Math.min(6, input.split('\n').length)}
          />
          {busy ? <button className="stop" onClick={stop}>■ Stop</button>
                : <button className="send" onClick={() => send()} disabled={!input.trim()}>Send</button>}
        </footer>
      </main>
    </div>
  )
}
