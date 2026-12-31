#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Native GTK3 + WebKit2 desktop application host for NOCA Studio with full-framerate
embedded Looking Glass (borderless X11 transient-docked OpenGL/EGL windows with native
XInput 2.0 seamless mouse + Right-Ctrl exclusive capture) and native SpiceClientGtk."""

import ctypes
import json
import os
import shutil
import signal
import subprocess
import sys

# KEY_RIGHTCTRL (evdev 97) works on every laptop & desktop keyboard for exclusive capture toggle.
CAPTURE_TOGGLE_KEY = "97"


def build_looking_glass_argv(lg_bin: str, shm: str, spice_port: int, title: str, width: int, height: int, fullscreen_exclusive: bool = False, pos_x: int = -1, pos_y: int = -1) -> list:
    """Build looking-glass-client command line tuned for full guest framerate and seamless mouse."""
    argv = [
        lg_bin,
        "-f", shm,
        f"lgmp:shmDevice={shm}",
        "lgmp:allowDMA=no",
        "-c", "127.0.0.1",
        "-p", str(spice_port or 5900),
        "-m", CAPTURE_TOGGLE_KEY,
        f"win:title={title}",
        "win:quickSplash=yes",
        "win:disableWaitingMessage=yes",
        "win:jitRender=yes",
        "win:fpsMin=-1",
        "win:showFPS=no",
        "lgmp:framePollInterval=1000",
        "egl:vsync=no",
        "opengl:vsync=no",
        "opengl:preventBuffer=yes",
        "input:scaleCursor=yes",
        "input:captureOnly=no",
        "input:releaseKeysOnFocusLoss=yes",
        "input:alwaysShowCursor=no",
        "input:hideCursor=yes",
        "input:showCursorDot=yes",
        "input:mouseRedraw=yes",
        "spice:input=yes",
        "spice:audio=yes",
        "spice:usbAudio=yes",
    ]
    if fullscreen_exclusive:
        argv.extend([
            "-F",
            "input:captureOnFocus=yes",
            "input:grabKeyboard=yes",
        ])
    else:
        argv.extend([
            "win:borderless=yes",
            "win:autoResize=no",
            f"win:size={max(64, int(width))}x{max(64, int(height))}",
            "input:captureOnFocus=yes",
            "input:captureOnStart=no",
            "input:grabKeyboard=yes",
            "input:grabKeyboardOnFocus=yes",
        ])
        if pos_x >= 0 and pos_y >= 0:
            argv.append(f"win:position={int(pos_x)}x{int(pos_y)}")
    return argv


class _XClientMessageData(ctypes.Union):
    _fields_ = [("l", ctypes.c_long * 5)]


class _XClientMessageEvent(ctypes.Structure):
    _fields_ = [
        ("type", ctypes.c_int),
        ("serial", ctypes.c_ulong),
        ("send_event", ctypes.c_int),
        ("display", ctypes.c_void_p),
        ("window", ctypes.c_ulong),
        ("message_type", ctypes.c_ulong),
        ("format", ctypes.c_int),
        ("data", _XClientMessageData),
    ]


class _XEvent(ctypes.Union):
    _fields_ = [("xclient", _XClientMessageEvent), ("pad", ctypes.c_long * 24)]


class X11Embedder:
    """Docks full-framerate native OpenGL/EGL looking-glass-client windows seamlessly
    over Studio monitor panes as borderless WM_TRANSIENT_FOR X11 windows (preserving
    100% native XInput 2.0 seamless mouse & Right-Ctrl exclusive capture), and embeds
    native SpiceClientGtk displays for non-KVMFR Linux VMs."""

    def __init__(self, parent_xid: int, notify_fn, win=None, overlay=None, slot_rects=None, gtk_mod=None, gdk_mod=None, webview=None):
        self.parent_xid = parent_xid
        self.notify = notify_fn
        self.win = win
        self.overlay = overlay
        self.slot_rects = slot_rects if slot_rects is not None else {}
        self.gtk = gtk_mod
        self.gdk = gdk_mod
        self.webview = webview
        self.procs = {}   # vm -> {proc, xid, rect, hidden, tries, exclusive}
        self.spices = {}  # vm -> {session, box, display, rect, hidden}
        self.last_hover_vm = None
        self.dpy = None
        self.x11 = None
        self._load_x11()

    def _load_x11(self) -> None:
        try:
            self.x11 = ctypes.CDLL("libX11.so.6")
            self.x11.XOpenDisplay.argtypes = [ctypes.c_char_p]
            self.x11.XOpenDisplay.restype = ctypes.c_void_p
            self.x11.XSetTransientForHint.argtypes = [ctypes.c_void_p, ctypes.c_ulong, ctypes.c_ulong]
            self.x11.XMoveResizeWindow.argtypes = [ctypes.c_void_p, ctypes.c_ulong, ctypes.c_int, ctypes.c_int, ctypes.c_uint, ctypes.c_uint]
            self.x11.XMapWindow.argtypes = [ctypes.c_void_p, ctypes.c_ulong]
            self.x11.XUnmapWindow.argtypes = [ctypes.c_void_p, ctypes.c_ulong]
            self.x11.XRaiseWindow.argtypes = [ctypes.c_void_p, ctypes.c_ulong]
            self.x11.XSetInputFocus.argtypes = [ctypes.c_void_p, ctypes.c_ulong, ctypes.c_int, ctypes.c_ulong]
            self.x11.XGetInputFocus.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_ulong), ctypes.POINTER(ctypes.c_int)]
            self.x11.XInternAtom.argtypes = [ctypes.c_void_p, ctypes.c_char_p, ctypes.c_int]
            self.x11.XInternAtom.restype = ctypes.c_ulong
            self.x11.XChangeProperty.argtypes = [
                ctypes.c_void_p, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_ulong,
                ctypes.c_int, ctypes.c_int, ctypes.c_void_p, ctypes.c_int,
            ]
            self.x11.XDefaultRootWindow.argtypes = [ctypes.c_void_p]
            self.x11.XDefaultRootWindow.restype = ctypes.c_ulong
            self.x11.XSendEvent.argtypes = [ctypes.c_void_p, ctypes.c_ulong, ctypes.c_int, ctypes.c_long, ctypes.POINTER(_XEvent)]
            self.x11.XFlush.argtypes = [ctypes.c_void_p]
            if os.environ.get("DISPLAY"):
                self.dpy = self.x11.XOpenDisplay(None)
        except Exception:
            self.dpy = None

    def _send_ewmh(self, target_xid: int, atom_name: bytes, d0: int = 0, d1: int = 0, d2: int = 0) -> None:
        if not self.dpy or not target_xid:
            return
        root = self.x11.XDefaultRootWindow(self.dpy)
        atom = self.x11.XInternAtom(self.dpy, atom_name, 0)
        ev = _XEvent()
        ev.xclient.type = 33  # ClientMessage
        ev.xclient.send_event = 1
        ev.xclient.display = self.dpy
        ev.xclient.window = target_xid
        ev.xclient.message_type = atom
        ev.xclient.format = 32
        ev.xclient.data.l[0] = d0
        ev.xclient.data.l[1] = d1
        ev.xclient.data.l[2] = d2
        # SubstructureRedirectMask | SubstructureNotifyMask = 0x180000
        self.x11.XSendEvent(self.dpy, root, 0, 0x180000, ctypes.byref(ev))
        self.x11.XFlush(self.dpy)

    def _window_origin(self):
        if self.win is not None:
            gw = self.win.get_window()
            if gw is not None:
                res = gw.get_origin()
                if isinstance(res, tuple) and len(res) >= 3:
                    return int(res[1]), int(res[2])
        return 0, 0

    def _to_root_rect(self, x: int, y: int, w: int, h: int):
        ox, oy = self._window_origin()
        return ox + x, oy + y, w, h

    def _mark_skip_taskbar_and_transient(self, xid: int) -> None:
        if not self.dpy or not xid:
            return
        if self.parent_xid:
            self.x11.XSetTransientForHint(self.dpy, xid, self.parent_xid)
        skip_tb = self.x11.XInternAtom(self.dpy, b"_NET_WM_STATE_SKIP_TASKBAR", 0)
        skip_pg = self.x11.XInternAtom(self.dpy, b"_NET_WM_STATE_SKIP_PAGER", 0)
        # _NET_WM_STATE_ADD = 1
        self._send_ewmh(xid, b"_NET_WM_STATE", 1, skip_tb, skip_pg)

    def _get_focused_xid(self) -> int:
        if not self.dpy:
            return 0
        focus = ctypes.c_ulong(0)
        revert = ctypes.c_int(0)
        self.x11.XGetInputFocus(self.dpy, ctypes.byref(focus), ctypes.byref(revert))
        return int(focus.value)

    def _focus_x11(self, xid: int) -> None:
        if self.dpy and xid:
            # Source indication 2 (pager) ensures GNOME Mutter activates immediately.
            self._send_ewmh(xid, b"_NET_ACTIVE_WINDOW", 2, 0, 0)

    def _is_our_app_active(self) -> bool:
        if self.win is not None and self.win.is_active():
            return True
        focused = self._get_focused_xid()
        our_xids = {self.parent_xid} | {e["xid"] for e in self.procs.values() if e.get("xid")}
        return focused in our_xids

    def poll_hover_focus(self) -> bool:
        """Monitor docked Looking Glass processes and late GLX window docking.
        Click inside a Looking Glass pane to focus & capture mouse/keyboard immediately
        (Right-Ctrl releases); do not auto-focus on hover so gliding across the Multi-VM
        Wall never traps the pointer unexpectedly."""
        if not self.dpy or not self.procs or self.gdk is None:
            return True
        for vm, entry in list(self.procs.items()):
            if entry["proc"].poll() is not None:
                rc = entry["proc"].returncode
                sys.stderr.write(f"[noca-shell] looking-glass-client exited vm={vm} rc={rc}\n")
                sys.stderr.flush()
                self.procs.pop(vm, None)
                self.notify(vm, "stopped", f"rc={rc}")
                continue
            if entry.get("hidden") or entry.get("exclusive"):
                continue
            if not entry.get("xid") and entry["proc"].poll() is None:
                found = self._find_window_id(entry["proc"].pid, f"noca-lg-embed-{vm}")
                if found:
                    entry["xid"] = found
                    self._mark_skip_taskbar_and_transient(found)
        return True

    def sync_to_window_origin(self) -> None:
        """Re-align all docked Looking Glass panes whenever the main GTK window moves."""
        if not self.dpy or not self.procs:
            return
        for entry in self.procs.values():
            if entry.get("exclusive") or not entry.get("xid") or entry.get("hidden"):
                continue
            rx, ry, rw, rh = self._to_root_rect(*entry["rect"])
            self.x11.XMoveResizeWindow(self.dpy, entry["xid"], rx, ry, rw, rh)
        self.x11.XFlush(self.dpy)

    def embed_lg(self, vm: str, shm: str, spice_port: int, rect: dict, glib, fullscreen_exclusive: bool = False) -> bool:
        self.stop_spice(vm)
        self.stop_lg(vm, silent=True)
        lg_bin = os.environ.get("VMFE_LOOKING_GLASS_BIN") or shutil.which("looking-glass-client")
        if not lg_bin:
            self.notify(vm, "error", "looking-glass-client not installed")
            return False
        if not shm or not os.path.exists(shm):
            self.notify(vm, "error", f"KVMFR shared memory not found: {shm}")
            return False

        w = max(64, int(rect.get("width", 800)))
        h = max(64, int(rect.get("height", 500)))
        x = max(0, int(rect.get("x", 0)))
        y = max(0, int(rect.get("y", 0)))
        rx, ry, _, _ = self._to_root_rect(x, y, w, h)
        title = f"noca-lg-embed-{vm}"
        argv = build_looking_glass_argv(lg_bin, shm, spice_port, title, w, h, fullscreen_exclusive, rx, ry)
        log_f = None
        try:
            log_f = open(f"/tmp/noca-lg-{vm}.log", "wb")
        except Exception:
            log_f = subprocess.DEVNULL
        proc = subprocess.Popen(argv, stdout=log_f, stderr=subprocess.STDOUT)
        if hasattr(log_f, "close"):
            log_f.close()
        sys.stderr.write(f"[noca-shell] embed_lg vm={vm} pid={proc.pid} shm={shm} spice={spice_port} rect=({rx},{ry},{w},{h})\n")
        sys.stderr.flush()
        entry = {"proc": proc, "xid": 0, "rect": (x, y, w, h), "hidden": False, "tries": 0, "found_at": 0, "exclusive": fullscreen_exclusive}
        self.procs[vm] = entry
        self.notify(vm, "starting", "")
        if not fullscreen_exclusive and glib is not None:
            glib.timeout_add(100, self._poll_dock, vm, title)
        elif fullscreen_exclusive:
            self.notify(vm, "fullscreen", "")
        return True

    def _poll_dock(self, vm: str, title: str) -> bool:
        entry = self.procs.get(vm)
        if not entry:
            return False
        if entry["proc"].poll() is not None:
            rc = entry["proc"].returncode
            sys.stderr.write(f"[noca-shell] _poll_dock vm={vm} exited rc={rc}\n")
            sys.stderr.flush()
            self.procs.pop(vm, None)
            self.notify(vm, "stopped", f"rc={rc}")
            return False
        entry["tries"] += 1
        xid = self._find_window_id(entry["proc"].pid, title)
        if not xid:
            if entry["tries"] > 80:
                self.notify(vm, "floating", "window opened externally")
                return False
            return True
        if xid != entry["xid"]:
            entry["xid"] = xid
            if not entry.get("found_at"):
                entry["found_at"] = entry["tries"]
            if self.dpy:
                self._mark_skip_taskbar_and_transient(xid)
                rx, ry, rw, rh = self._to_root_rect(*entry["rect"])
                self.x11.XMoveResizeWindow(self.dpy, xid, rx, ry, rw, rh)
                if entry["hidden"]:
                    self.x11.XUnmapWindow(self.dpy, xid)
                else:
                    self.x11.XMapWindow(self.dpy, xid)
                    self.x11.XRaiseWindow(self.dpy, xid)
                self.x11.XFlush(self.dpy)
                sys.stderr.write(f"[noca-shell] docked vm={vm} xid={xid} rect=({rx},{ry},{rw},{rh})\n")
                sys.stderr.flush()
                self.notify(vm, "embedded", "")
        # Keep watching for 2.0s after first finding the window in case GLX visual recreates it!
        return (entry["tries"] - entry.get("found_at", entry["tries"])) < 20

    def _find_window_id(self, pid: int, title: str) -> int:
        if not shutil.which("xdotool"):
            return 0
        for args in (
            ["xdotool", "search", "--onlyvisible", "--name", title],
            ["xdotool", "search", "--onlyvisible", "--pid", str(pid)],
        ):
            try:
                out = subprocess.check_output(args, stderr=subprocess.DEVNULL, text=True).strip()
                if out:
                    return int(out.splitlines()[-1].strip())
            except Exception:
                pass
        return 0

    def embed_spice(self, vm: str, spice_port: int, rect: dict) -> bool:
        """Embed native full-framerate SpiceClientGtk.Display with seamless mouse."""
        if self.overlay is None or self.gtk is None or spice_port <= 0:
            return False
        self.stop_lg(vm)
        self.stop_spice(vm)
        try:
            import gi
            gi.require_version("SpiceClientGLib", "2.0")
            gi.require_version("SpiceClientGtk", "3.0")
            from gi.repository import GObject, SpiceClientGLib, SpiceClientGtk
        except Exception:
            return False

        w = max(64, int(rect.get("width", 800)))
        h = max(64, int(rect.get("height", 500)))
        x = max(0, int(rect.get("x", 0)))
        y = max(0, int(rect.get("y", 0)))

        box = self.gtk.EventBox()
        self.slot_rects[box] = (x, y, w, h)
        self.overlay.add_overlay(box)
        box.show()
        self.overlay.queue_resize()

        session = SpiceClientGLib.Session()
        session.set_property("uri", f"spice://127.0.0.1:{spice_port}")
        entry = {"session": session, "box": box, "display": None, "rect": (x, y, w, h), "hidden": False}
        self.spices[vm] = entry

        def on_channel_new(_sess, ch):
            if isinstance(ch, SpiceClientGLib.DisplayChannel) and entry["display"] is None:
                disp = SpiceClientGtk.Display.new(session, ch.get_property("channel-id"))
                disp.set_property("scaling", True)
                disp.set_property("resize-guest", False)
                disp.set_property("grab-keyboard", True)
                disp.set_property("grab-mouse", False)
                disp.set_can_focus(True)
                disp.connect("button-press-event", lambda w, _e: (w.grab_focus(), False)[1])
                disp.show()
                box.add(disp)
                entry["display"] = disp
                self.notify(vm, "spice_embedded", "")

        GObject.Object.connect(session, "channel-new", on_channel_new)
        session.connect()
        return True

    def move_lg(self, vm: str, rect: dict, visible: bool = True) -> None:
        self._move_one(vm, rect, visible, flush=True)

    def _move_one(self, vm: str, rect: dict, visible: bool, flush: bool) -> None:
        x = max(0, int(rect.get("x", 0)))
        y = max(0, int(rect.get("y", 0)))
        w = max(64, int(rect.get("width", 800)))
        h = max(64, int(rect.get("height", 500)))

        entry = self.procs.get(vm)
        if entry and not entry.get("exclusive"):
            entry["rect"] = (x, y, w, h)
            entry["hidden"] = not visible
            if self.dpy and entry["xid"]:
                rx, ry, rw, rh = self._to_root_rect(x, y, w, h)
                self.x11.XMoveResizeWindow(self.dpy, entry["xid"], rx, ry, rw, rh)
                if visible:
                    self.x11.XMapWindow(self.dpy, entry["xid"])
                    self.x11.XRaiseWindow(self.dpy, entry["xid"])
                else:
                    self.x11.XUnmapWindow(self.dpy, entry["xid"])
                if flush:
                    self.x11.XFlush(self.dpy)

        sp = self.spices.get(vm)
        if sp:
            sp["rect"] = (x, y, w, h)
            sp["hidden"] = not visible
            self.slot_rects[sp["box"]] = (x, y, w, h)
            sp["box"].set_visible(visible)
            if self.overlay is not None:
                self.overlay.queue_resize()

    def sync_batch(self, items: list) -> None:
        for it in items:
            self._move_one(it.get("vm", ""), it, bool(it.get("visible", True)), flush=False)
        if self.dpy:
            self.x11.XFlush(self.dpy)

    def set_all_visible(self, visible: bool) -> None:
        for entry in self.procs.values():
            if entry.get("exclusive"):
                continue
            entry["hidden"] = not visible
            if self.dpy and entry["xid"]:
                if visible:
                    rx, ry, rw, rh = self._to_root_rect(*entry["rect"])
                    self.x11.XMoveResizeWindow(self.dpy, entry["xid"], rx, ry, rw, rh)
                    self.x11.XMapWindow(self.dpy, entry["xid"])
                    self.x11.XRaiseWindow(self.dpy, entry["xid"])
                else:
                    self.x11.XUnmapWindow(self.dpy, entry["xid"])
        for sp in self.spices.values():
            sp["hidden"] = not visible
            sp["box"].set_visible(visible)
        if self.dpy:
            self.x11.XFlush(self.dpy)

    def stop_lg(self, vm: str, silent: bool = False) -> None:
        entry = self.procs.pop(vm, None)
        if entry:
            if entry["proc"].poll() is None:
                try:
                    entry["proc"].terminate()
                except Exception:
                    pass
            if not silent:
                self.notify(vm, "stopped", "")

    def stop_spice(self, vm: str) -> None:
        sp = self.spices.pop(vm, None)
        if sp:
            try:
                sp["session"].disconnect()
            except Exception:
                pass
            box = sp.get("box")
            if box is not None:
                self.slot_rects.pop(box, None)
                if self.overlay is not None:
                    try:
                        self.overlay.remove(box)
                    except Exception:
                        pass
                try:
                    box.destroy()
                except Exception:
                    pass

    def stop_all(self) -> None:
        for vm in list(self.procs.keys()):
            self.stop_lg(vm)
        for vm in list(self.spices.keys()):
            self.stop_spice(vm)


def run_gtk3(url: str, title: str, width: int, height: int) -> None:
    if os.environ.get("DISPLAY") and not os.environ.get("GDK_BACKEND"):
        # X11/XWayland enables native X11 transient docking for borderless Looking Glass windows.
        os.environ["GDK_BACKEND"] = "x11"
    try:
        import gi
        gi.require_version("Gdk", "3.0")
        gi.require_version("Gtk", "3.0")
        try:
            gi.require_version("WebKit2", "4.1")
        except ValueError:
            gi.require_version("WebKit2", "4.0")
        from gi.repository import Gdk, GLib, Gtk, WebKit2
    except Exception as exc:
        sys.stderr.write(
            f"[noca-studio] Native GTK3 + WebKit2 runtime unavailable ({exc}).\n"
            "Install host GUI deps with `./scripts/quickstart.sh` or `vmfe host-setup`, "
            "or run with `noca-studio --web` / `noca-studio --headless`.\n"
        )
        raise SystemExit(1) from exc

    settings_gtk = Gtk.Settings.get_default()
    if settings_gtk is not None:
        settings_gtk.set_property("gtk-application-prefer-dark-theme", True)

    win = Gtk.Window(title=title)
    win.set_default_size(width, height)
    win.set_position(Gtk.WindowPosition.CENTER)

    ucm = WebKit2.UserContentManager()
    ucm.add_script(WebKit2.UserScript(
        "window.__NOCA_NATIVE__ = true;",
        WebKit2.UserContentInjectedFrames.TOP_FRAME,
        WebKit2.UserScriptInjectionTime.START,
        None, None,
    ))
    ucm.register_script_message_handler("nocaNative")

    wv = WebKit2.WebView.new_with_user_content_manager(ucm)
    rgba = Gdk.RGBA()
    rgba.parse("#111111")
    wv.set_background_color(rgba)
    ws = wv.get_settings()
    ws.set_enable_developer_extras(True)
    ws.set_enable_webgl(True)
    ws.set_hardware_acceleration_policy(WebKit2.HardwareAccelerationPolicy.ALWAYS)

    overlay = Gtk.Overlay()
    overlay.add(wv)
    slot_rects = {}

    def on_get_child_pos(_ov, widget, alloc):
        rect = slot_rects.get(widget)
        if rect is None:
            return False
        alloc.x, alloc.y, alloc.width, alloc.height = rect
        return True

    overlay.connect("get-child-position", on_get_child_pos)

    embedder_box = [None]
    is_fs_box = [False]
    was_iconified_box = [False]

    def run_js(code: str) -> None:
        GLib.idle_add(lambda: (wv.run_javascript(code, None, None), False)[1])

    def notify_lg(vm: str, status: str, detail: str = "") -> None:
        payload = json.dumps({"vm": vm, "status": status, "detail": detail})
        run_js(f"window.__onNativeLGStatus && window.__onNativeLGStatus({payload});")

    def ensure_embedder():
        if embedder_box[0] is None:
            gdk_win = win.get_window()
            parent_xid = gdk_win.get_xid() if gdk_win and hasattr(gdk_win, "get_xid") else 0
            emb = X11Embedder(
                parent_xid, notify_lg, win=win, overlay=overlay, slot_rects=slot_rects,
                gtk_mod=Gtk, gdk_mod=Gdk, webview=wv,
            )
            embedder_box[0] = emb
            GLib.timeout_add(40, emb.poll_hover_focus)
        return embedder_box[0]

    def on_script_msg(_ucm, js_res):
        try:
            msg = json.loads(js_res.get_js_value().to_string())
        except Exception:
            return
        act = msg.get("action")
        if act == "set_fullscreen":
            win.fullscreen() if msg.get("enabled") else win.unfullscreen()
            return
        emb = ensure_embedder()
        if act == "embed_lg":
            emb.embed_lg(msg.get("vm", ""), msg.get("shm", ""), int(msg.get("spice_port", 5900)), msg, GLib, bool(msg.get("exclusive", False)))
        elif act == "embed_spice":
            emb.embed_spice(msg.get("vm", ""), int(msg.get("spice_port", 0)), msg)
        elif act == "move_lg":
            emb.move_lg(msg.get("vm", ""), msg, bool(msg.get("visible", True)))
        elif act == "sync_lg_batch":
            emb.sync_batch(msg.get("items", []))
        elif act == "stop_lg":
            emb.stop_lg(msg.get("vm", ""))
            emb.stop_spice(msg.get("vm", ""))
        elif act == "stop_all_lg":
            emb.stop_all()
        elif act == "hide_all_lg":
            emb.set_all_visible(False)
        elif act == "show_all_lg":
            emb.set_all_visible(True)

    def on_win_state(_w, ev):
        is_fs = bool(ev.new_window_state & Gdk.WindowState.FULLSCREEN)
        is_fs_box[0] = is_fs
        if embedder_box[0] is not None:
            iconified = bool(ev.new_window_state & Gdk.WindowState.ICONIFIED)
            if iconified and not was_iconified_box[0]:
                embedder_box[0].set_all_visible(False)
            elif not iconified and was_iconified_box[0]:
                embedder_box[0].set_all_visible(True)
            was_iconified_box[0] = iconified
        run_js(f"window.__onNativeFullscreen && window.__onNativeFullscreen({json.dumps(is_fs)});")
        return False

    def on_key_press(_w, ev):
        if ev.keyval == Gdk.KEY_F11:
            win.unfullscreen() if is_fs_box[0] else win.fullscreen()
            return True
        return False

    def on_configure(_w, _ev):
        if embedder_box[0] is not None:
            embedder_box[0].sync_to_window_origin()
        run_js("window.__onNativeResize && window.__onNativeResize();")
        return False

    ucm.connect("script-message-received::nocaNative", on_script_msg)
    win.connect("window-state-event", on_win_state)
    win.connect("key-press-event", on_key_press)
    win.connect("configure-event", on_configure)

    def on_destroy(*_):
        if embedder_box[0] is not None:
            embedder_box[0].stop_all()
        Gtk.main_quit()

    wv.load_uri(url)
    win.add(overlay)
    win.connect("destroy", on_destroy)
    signal.signal(signal.SIGINT, lambda *_: on_destroy())
    signal.signal(signal.SIGTERM, lambda *_: on_destroy())
    win.show_all()
    Gtk.main()


def main() -> int:
    url = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:7740"
    title = sys.argv[2] if len(sys.argv) > 2 else "NOCA Studio"
    width = int(sys.argv[3]) if len(sys.argv) > 3 else 1560
    height = int(sys.argv[4]) if len(sys.argv) > 4 else 960
    run_gtk3(url, title, width, height)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
