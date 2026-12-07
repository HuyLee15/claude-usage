import Clutter from 'gi://Clutter';
import Gio from 'gi://Gio';
import GLib from 'gi://GLib';
import GObject from 'gi://GObject';
import St from 'gi://St';

import {Extension} from 'resource:///org/gnome/shell/extensions/extension.js';
import * as Main from 'resource:///org/gnome/shell/ui/main.js';
import * as PanelMenu from 'resource:///org/gnome/shell/ui/panelMenu.js';
import * as PopupMenu from 'resource:///org/gnome/shell/ui/popupMenu.js';

// The CLI caches results and backs off on 429 itself, so polling it is cheap; this only bounds staleness.
const POLL_SECONDS = 120;
// A weekly window this full blocks the account regardless of the 5-hour number, so the panel calls it out.
const WEEK_ALERT = 90;

// GNOME Shell's PATH usually lacks ~/.local/bin, where `make install` puts the binary.
function findBinary() {
    return GLib.find_program_in_path('claude-usage') ??
        GLib.build_filenamev([GLib.get_home_dir(), '.local', 'bin', 'claude-usage']);
}

function level(utilization) {
    if (utilization >= 90)
        return 'crit';
    if (utilization >= 70)
        return 'warn';
    return 'ok';
}

function pct(win) {
    return win ? `${Math.round(win.utilization)}%` : '—';
}

function formatDuration(ms) {
    const minutes = Math.floor(ms / 60000);
    const days = Math.floor(minutes / 1440);
    const hours = Math.floor(minutes / 60) % 24;
    if (days > 0)
        return `${days}d${hours}h`;
    if (hours > 0)
        return `${hours}h${String(minutes % 60).padStart(2, '0')}m`;
    if (minutes > 0)
        return `${minutes}m`;
    return `${Math.max(0, Math.floor(ms / 1000))}s`;
}

function resets(win) {
    if (!win?.resets_at)
        return '';
    const ms = Date.parse(win.resets_at) - Date.now();
    return ms > 0 ? formatDuration(ms) : 'now';
}

// Menu colours for the dark shell theme; the top bar takes the same values from stylesheet.css.
const COLOR = {
    ok: '#3fb950',
    warn: '#d29922',
    crit: '#f85149',
    muted: '#8b949e',
    track: '#3d444d',
    // Purple stays apart from the green/amber/red usage levels it sits next to.
    claude: '#bc8cff',
};
const BAR_CELLS = 10;

function esc(text) {
    return GLib.markup_escape_text(String(text), -1);
}

function span(color, text, bold = false) {
    return `<span foreground="${color}"${bold ? ' weight="bold"' : ''}>${esc(text)}</span>`;
}

function setMarkup(label, markup) {
    label.clutter_text.set_markup(markup);
}

function bar(win) {
    const filled = win ? Math.min(BAR_CELLS, Math.max(0, Math.round(win.utilization / 100 * BAR_CELLS))) : 0;
    const color = win ? COLOR[level(win.utilization)] : COLOR.track;
    return span(color, '█'.repeat(filled)) + span(COLOR.track, '█'.repeat(BAR_CELLS - filled));
}

function windowCell(name, win) {
    const color = win ? COLOR[level(win.utilization)] : COLOR.muted;
    return `${span(COLOR.muted, name)} ${span(color, pct(win).padStart(4), true)} ${bar(win)} ` +
        span(COLOR.muted, resets(win).padEnd(6));
}

// shortError keeps the error row as narrow as the usage row: no backoff note, no response body.
function shortError(result) {
    const reason = result.error.replace(/; next try in \S+$/, '');
    if (reason.startsWith('login required'))
        return `login required: claude-usage login ${result.name}`;
    if (reason.startsWith('rate limited'))
        return 'rate limited';
    const status = reason.match(/^HTTP \d{3}/);
    if (status)
        return status[0];
    const detail = reason.split(': ').pop();
    return detail.length > 40 ? `${detail.slice(0, 39)}…` : detail;
}

function describe(result) {
    let head = `<b>${esc(result.name)}</b>  ${span(COLOR.muted, result.email ?? '')}`;
    if (result.claude_code === 'active')
        head += `  ${span(COLOR.claude, '● Claude Code', true)}`;
    const lines = [head];
    const u = result.usage;
    if (u) {
        lines.push(`  ${windowCell('5h  ', u.five_hour)}  ${windowCell('week', u.seven_day)}`);
    }
    if (result.error) {
        // Stale numbers are still shown above, so their failure is a warning rather than an outage.
        let line = `  ${span(result.stale ? COLOR.warn : COLOR.crit, `⚠ ${shortError(result)}`)}`;
        if (result.stale && result.fetched_at)
            line += span(COLOR.muted, ` · ${formatDuration(Date.now() - Date.parse(result.fetched_at))} old`);
        lines.push(line);
    }
    return lines.join('\n');
}

function loginMarkup(login) {
    const email = login.email ?? login.folder;
    return login.account ? `<b>${esc(login.account)}</b> ${span(COLOR.muted, email)}` : esc(email);
}

// runCli runs the binary and calls done(ok, text) with stdout on success or the error message otherwise.
// A cancelled run calls nothing. Returns the process, or null when it could not start.
function runCli(args, cancellable, done) {
    const argv = [findBinary(), ...args];
    let proc;
    try {
        proc = Gio.Subprocess.new(argv, Gio.SubprocessFlags.STDOUT_PIPE | Gio.SubprocessFlags.STDERR_PIPE);
    } catch (e) {
        done(false, `cannot run ${argv[0]}: ${e.message}`);
        return null;
    }
    proc.communicate_utf8_async(null, cancellable, (p, res) => {
        let stdout, stderr;
        try {
            [, stdout, stderr] = p.communicate_utf8_finish(res);
        } catch (e) {
            if (!e.matches?.(Gio.IOErrorEnum, Gio.IOErrorEnum.CANCELLED))
                done(false, e.message);
            return;
        }
        if (!p.get_successful()) {
            done(false, (stderr || stdout || 'claude-usage failed').trim().replace(/^error: /, ''));
            return;
        }
        done(true, stdout);
    });
    return proc;
}

const UsageIndicator = GObject.registerClass(
class UsageIndicator extends PanelMenu.Button {
    _init() {
        super._init(0.0, 'Claude Usage');
        this._box = new St.BoxLayout({style_class: 'claude-usage-box', y_align: Clutter.ActorAlign.CENTER});
        this._box.add_child(new St.Label({text: 'Claude …', y_align: Clutter.ActorAlign.CENTER}));
        this.add_child(this._box);

        this._accounts = new PopupMenu.PopupMenuSection();
        this.menu.addMenuItem(this._accounts);
        this.menu.addMenuItem(new PopupMenu.PopupSeparatorMenuItem());

        // Saved Claude Code logins, independent of the usage accounts: the login in use may have no usage row.
        this._login = new PopupMenu.PopupSubMenuMenuItem('Claude Code login');
        this._loginList = new PopupMenu.PopupMenuSection();
        this._login.menu.addMenuItem(this._loginList);
        this._login.menu.addMenuItem(new PopupMenu.PopupSeparatorMenuItem());
        // Every refresh already saves the active login; this is for right before a /login with another account.
        const saveItem = new PopupMenu.PopupMenuItem('Save current login now');
        saveItem.connect('activate', () => this._runAction(['switch', '--save']));
        this._login.menu.addMenuItem(saveItem);
        this.menu.addMenuItem(this._login);

        this._status = new PopupMenu.PopupMenuItem('Loading…', {reactive: false});
        this.menu.addMenuItem(this._status);
        const refreshItem = new PopupMenu.PopupMenuItem('Refresh now');
        refreshItem.connect('activate', () => this.refresh(true));
        this.menu.addMenuItem(refreshItem);
        // Opening the menu re-reads the CLI cache so countdowns are current; it does not hit the API early.
        this.menu.connect('open-state-changed', (_menu, open) => {
            if (open) {
                this.refresh(false);
                this._loadLogins();
            }
        });

        this._proc = null;
        this._cancellable = null;
        this._loginsProc = null;
        this._loginsCancellable = null;
        this._actionProc = null;
        this._actionCancellable = null;
    }

    refresh(force) {
        if (this._proc)
            return;
        const args = ['--json'];
        if (force)
            args.push('--force');
        this._cancellable = new Gio.Cancellable();
        this._proc = runCli(args, this._cancellable, (ok, text) => {
            this._proc = null;
            this._cancellable = null;
            if (!ok) {
                this._showFailure(text);
                return;
            }
            try {
                this._render(JSON.parse(text));
            } catch (e) {
                this._showFailure(`unexpected output: ${e.message}`);
            }
        });
    }

    // _runAction runs a claude-usage command that changes the Claude Code login, reports it, then re-reads usage.
    _runAction(args) {
        if (this._actionProc)
            return;
        this._actionCancellable = new Gio.Cancellable();
        this._actionProc = runCli(args, this._actionCancellable, (ok, text) => {
            this._actionProc = null;
            this._actionCancellable = null;
            Main.notify(ok ? 'Claude Code login' : 'Claude Code login: failed', text.trim());
            this.refresh(false);
            this._loadLogins();
        });
    }

    _loadLogins() {
        if (this._loginsProc)
            return;
        this._loginsCancellable = new Gio.Cancellable();
        this._loginsProc = runCli(['switch', '--json'], this._loginsCancellable, (ok, text) => {
            this._loginsProc = null;
            this._loginsCancellable = null;
            this._loginList.removeAll();
            let logins = [];
            try {
                if (!ok)
                    throw new Error(text);
                logins = JSON.parse(text);
            } catch (e) {
                setMarkup(this._login.label, `Claude Code ${span(COLOR.crit, '⚠')}`);
                this._addLoginItem(span(COLOR.crit, e.message));
                return;
            }
            const active = logins.find(l => l.active);
            setMarkup(this._login.label, `Claude Code  ${active
                ? span(COLOR.claude, active.account ?? active.email ?? active.folder, true)
                : span(COLOR.muted, 'not saved')}`);
            for (const l of logins) {
                if (l.active) {
                    this._addLoginItem(`${span(COLOR.claude, '●', true)} ${loginMarkup(l)}  ${span(COLOR.claude, 'in use')}`);
                } else if (l.expired) {
                    this._addLoginItem(`${span(COLOR.track, '○')} ${loginMarkup(l)}  ${span(COLOR.crit, 'expired, /login again')}`);
                } else {
                    const item = this._addLoginItem(`${span(COLOR.muted, '○')} ${loginMarkup(l)}`, true);
                    item.connect('activate', () => this._runAction(['switch', l.folder]));
                }
            }
        });
    }

    _addLoginItem(markup, reactive = false) {
        const item = new PopupMenu.PopupMenuItem('', {reactive});
        setMarkup(item.label, markup);
        this._loginList.addMenuItem(item);
        return item;
    }

    _render(results) {
        this._box.destroy_all_children();
        this._accounts.removeAll();
        for (const r of results) {
            const five = r.usage?.five_hour;
            const week = r.usage?.seven_day;
            const worst = Math.max(five?.utilization ?? 0, week?.utilization ?? 0);
            let text = five ? pct(five) : '—';
            if ((week?.utilization ?? 0) >= WEEK_ALERT)
                text += `·w${pct(week)}`;
            let cls = r.usage ? `claude-usage-${level(worst)}` : 'claude-usage-none';
            if (r.stale)
                cls = 'claude-usage-stale';
            const active = r.claude_code === 'active';
            this._box.add_child(new St.Label({
                text: active ? `▸${r.name}` : r.name,
                style_class: active ? 'claude-usage-name claude-usage-name-active' : 'claude-usage-name',
                y_align: Clutter.ActorAlign.CENTER,
            }));
            this._box.add_child(new St.Label({text, style_class: cls, y_align: Clutter.ActorAlign.CENTER}));

            const item = new PopupMenu.PopupMenuItem('', {reactive: false});
            item.label.add_style_class_name('claude-usage-detail');
            setMarkup(item.label, describe(r));
            this._accounts.addMenuItem(item);
        }
        setMarkup(this._status.label, span(COLOR.muted, `Updated ${new Date().toLocaleTimeString()}`));
    }

    _showFailure(message) {
        this._box.destroy_all_children();
        this._box.add_child(new St.Label({text: 'Claude ⚠', style_class: 'claude-usage-crit', y_align: Clutter.ActorAlign.CENTER}));
        setMarkup(this._status.label, span(COLOR.crit, message));
    }

    destroy() {
        this._cancellable?.cancel();
        this._proc?.force_exit();
        this._loginsCancellable?.cancel();
        this._loginsProc?.force_exit();
        this._actionCancellable?.cancel();
        this._actionProc?.force_exit();
        super.destroy();
    }
});

export default class ClaudeUsageExtension extends Extension {
    enable() {
        this._indicator = new UsageIndicator();
        Main.panel.addToStatusArea(this.uuid, this._indicator);
        this._indicator.refresh(false);
        this._timer = GLib.timeout_add_seconds(GLib.PRIORITY_DEFAULT, POLL_SECONDS, () => {
            this._indicator.refresh(false);
            return GLib.SOURCE_CONTINUE;
        });
    }

    disable() {
        if (this._timer) {
            GLib.source_remove(this._timer);
            this._timer = null;
        }
        this._indicator?.destroy();
        this._indicator = null;
    }
}
