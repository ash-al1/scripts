"""On-demand Sway status, open windows, and desktop notifications."""

import ctypes
import datetime as dt
import json
import logging
import os
import re
import signal
import socket
import sqlite3
import struct
import subprocess
import threading
import time
from pathlib import Path

import cairo
import gi

gi.require_version("Gtk", "3.0")
gi.require_version("Gdk", "3.0")
gi.require_foreign("cairo")
from gi.repository import Gdk, Gio, GLib, Gtk, Pango

LOGGER = logging.getLogger(__name__)

WIDTH = 310
GAP = 9
HOLD_MS = 1000
STATUS_MS = 1000
PEEK_MS = 4500
ALERT_MS = 7000
HISTORY_LIMIT = 200
BAR_ID = "sway-peek-keys"
TAP_BINDING = "nop sway-peek-tap"
BUS = "org.freedesktop.Notifications"
OBJECT = "/org/freedesktop/Notifications"
CSS = b"""
window.sway-peek, .sway-peek viewport, .sway-peek scrolledwindow {
    background: transparent;
}
.sway-peek .card {
    background: #070a08;
    color: #edf0e8;
    border: 1px solid #929894;
    border-radius: 5px;
    box-shadow: inset 0 0 0 4px #191d1b;
    padding: 12px 14px;
    font: 16px sans-serif;
}
.sway-peek .card label { color: #edf0e8; }
.sway-peek .status-card { padding-left: 9px; padding-right: 9px; }
.sway-peek .status-card label { color: #c2e0c5; font-family: monospace; }
.sway-peek .status-card separator { background: #32443a; min-width: 1px; }
.sway-peek .critical-card {
    background: #1d150b;
    border-color: #c8a66a;
    box-shadow: inset 0 0 0 4px #30291d;
}
.sway-peek .critical-card label { color: #fff0d1; }
.sway-peek button {
    background: #171c18;
    border: 1px solid #758079;
    border-radius: 3px;
    box-shadow: none;
    text-shadow: none;
    padding: 2px 7px;
}
.sway-peek .clear-button {
    background: #070a08;
    color: #edf0e8;
    border: 1px solid #929894;
    border-radius: 5px;
    box-shadow: inset 0 0 0 4px #191d1b;
    padding: 7px 14px;
    font: 16px sans-serif;
}
.sway-peek .clear-button:hover { background: #171c18; }
"""
INTERFACE = """
<node><interface name="org.freedesktop.Notifications">
<method name="GetCapabilities"><arg type="as" direction="out"/></method>
<method name="GetServerInformation">
  <arg type="s" direction="out"/><arg type="s" direction="out"/>
  <arg type="s" direction="out"/><arg type="s" direction="out"/>
</method>
<method name="Notify">
  <arg type="s" direction="in"/><arg type="u" direction="in"/>
  <arg type="s" direction="in"/><arg type="s" direction="in"/>
  <arg type="s" direction="in"/><arg type="as" direction="in"/>
  <arg type="a{sv}" direction="in"/><arg type="i" direction="in"/>
  <arg type="u" direction="out"/>
</method>
<method name="CloseNotification"><arg type="u" direction="in"/></method>
<signal name="NotificationClosed"><arg type="u"/><arg type="u"/></signal>
<signal name="ActionInvoked"><arg type="u"/><arg type="s"/></signal>
</interface></node>
"""


def read_json(*command):
    try:
        raw = subprocess.check_output(command, timeout=0.8, stderr=subprocess.DEVNULL)
        return json.loads(raw)
    except (OSError, subprocess.SubprocessError, ValueError):
        LOGGER.warning("Could not read %s", " ".join(command))
        return None


def volume_status():
    def query(command):
        return subprocess.check_output(
            ("pactl", command, "@DEFAULT_SINK@"),
            env={**os.environ, "LC_ALL": "C"},
            stderr=subprocess.DEVNULL,
            text=True,
            timeout=0.8,
        )

    try:
        level = re.search(r"(\d+)%", query("get-sink-volume"))
        muted = "yes" in query("get-sink-mute")
    except (OSError, subprocess.SubprocessError):
        level = None
    if level is None:
        return "× --"
    return f"{'×' if muted else '♪'} {level[1]}%"


def bluetooth_status():
    try:
        objects = (
            Gio.bus_get_sync(Gio.BusType.SYSTEM, None)
            .call_sync(
                "org.bluez",
                "/",
                "org.freedesktop.DBus.ObjectManager",
                "GetManagedObjects",
                None,
                GLib.VariantType.new("(a{oa{sa{sv}}})"),
                Gio.DBusCallFlags.NO_AUTO_START,
                500,
                None,
            )
            .unpack()[0]
        )
    except GLib.Error:
        objects = {}
    for _path, interfaces in sorted(objects.items()):
        adapter = interfaces.get("org.bluez.Adapter1")
        if adapter:
            # The address only fits beside the other columns without its colons.
            address = adapter["Address"].replace(":", "")
            return f"{'ᛒ' if adapter['Powered'] else '×'} {address}"
    return "× no bt"


def system_status():
    """Return the text of the three status columns, each up to two lines."""
    batteries = []
    for path in Path("/sys/class/power_supply").glob("BAT*/capacity"):
        try:
            batteries.append(int(path.read_text()))
        except (OSError, ValueError):
            continue
    levels = [volume_status()]
    if batteries:
        levels.insert(0, f"ϟ {round(sum(batteries) / len(batteries))}%")

    # Ask the kernel which source address it would use, without sending a packet.
    routes = read_json("ip", "-j", "-4", "route", "get", "192.0.2.1")
    address = (routes[0].get("prefsrc") if routes else None) or "no ip"
    return [
        dt.datetime.now().strftime("%b %-d\n%H:%M"),
        "\n".join(levels),
        f"{address}\n{bluetooth_status()}",
    ]


def open_workspaces(tree):
    def children(node):
        return (*node.get("nodes", ()), *node.get("floating_nodes", ()))

    def window_count(node):
        if node.get("app_id") or node.get("window") or node.get("pid"):
            return 1
        return sum(map(window_count, children(node)))

    workspaces = []
    for output in tree.get("nodes", ()):
        if output.get("type") != "output" or output.get("name") == "__i3":
            continue
        for workspace in children(output):
            if workspace.get("type") != "workspace":
                continue
            count = window_count(workspace)
            if count:
                name = workspace["name"]
                prefix, delimiter, label = name.partition(":")
                if delimiter and prefix.isdecimal():
                    name = label
                workspaces.append((workspace.get("num", -1), name, count))
    return [
        (name, count)
        for _, name, count in sorted(
            workspaces, key=lambda entry: (entry[0] < 0, *entry[:2])
        )
    ]


def layer_window():
    # Ubuntu ships GTK layer-shell as a shared library without its GI typelib.
    shell = ctypes.CDLL("libgtk-layer-shell.so.0")
    shell.gtk_layer_is_supported.restype = ctypes.c_int
    if not shell.gtk_layer_is_supported():
        raise RuntimeError("Sway layer-shell is unavailable on this display")
    pointer = ctypes.pythonapi.PyCapsule_GetPointer
    pointer.argtypes = (ctypes.py_object, ctypes.c_char_p)
    pointer.restype = ctypes.c_void_p

    window = Gtk.Window()
    window.set_accept_focus(False)
    window.set_decorated(False)
    window.set_resizable(False)
    window.set_app_paintable(True)
    window.set_visual(window.get_screen().get_rgba_visual())
    window.get_style_context().add_class("sway-peek")

    def call(name, *args):
        function = getattr(shell, f"gtk_layer_{name}")
        function.restype = None
        function.argtypes = (ctypes.c_void_p, *(ctypes.c_int for _ in args))
        function(pointer(window.__gpointer__, None), *args)

    call("init_for_window")
    call("set_layer", 3)  # Overlay
    call("set_keyboard_mode", 0)  # No keyboard focus
    call("set_exclusive_zone", 0)
    for edge in (1, 2):  # Right, top
        call("set_anchor", edge, 1)
        call("set_margin", edge, 14)
    call("set_margin", 3, 14)  # Bottom

    def set_full_height(enabled):
        call("set_anchor", 3, int(enabled))

    return window, set_full_height


def text_label(text, *, bold=False, lines=None):
    label = Gtk.Label(xalign=0)
    label.set_line_wrap(True)
    label.set_line_wrap_mode(Pango.WrapMode.WORD_CHAR)
    label.set_max_width_chars(25)
    label.set_text(text)
    if bold:
        attrs = Pango.AttrList()
        attrs.insert(Pango.attr_weight_new(Pango.Weight.BOLD))
        label.set_attributes(attrs)
    if lines is not None:
        label.set_lines(lines)
        label.set_ellipsize(Pango.EllipsizeMode.END)
    return label


def card():
    box = Gtk.Box(orientation=Gtk.Orientation.VERTICAL, spacing=4)
    box.get_style_context().add_class("card")
    return box


def replace_child(container, widget):
    child = container.get_child()
    if child is not None:
        container.remove(child)
    container.add(widget)
    widget.show_all()


def remove_timer(source):
    if source:
        GLib.source_remove(source)


class Overlay:
    def __init__(self, invoke, dismiss, clear_all):
        self.invoke = invoke
        self.dismiss = dismiss
        self.window, self.set_full_height = layer_window()
        provider = Gtk.CssProvider()
        provider.load_from_data(CSS)
        Gtk.StyleContext.add_provider_for_screen(
            self.window.get_screen(), provider, Gtk.STYLE_PROVIDER_PRIORITY_APPLICATION
        )
        self.stack = Gtk.Box(orientation=Gtk.Orientation.VERTICAL, spacing=GAP)
        self.stack.set_size_request(WIDTH, -1)
        self.window.add(self.stack)
        self.summary = Gtk.Box(orientation=Gtk.Orientation.VERTICAL, spacing=GAP)
        self.stack.pack_start(self.summary, False, False, 0)
        self.clear = Gtk.Button(label="Clear")
        self.clear.get_style_context().add_class("clear-button")
        self.clear.set_can_focus(False)
        self.clear.connect("clicked", lambda *_args: clear_all())
        self.stack.pack_start(self.clear, False, False, 0)
        self.scroll = Gtk.ScrolledWindow()
        self.scroll.set_policy(Gtk.PolicyType.NEVER, Gtk.PolicyType.EXTERNAL)
        self.scroll.set_overlay_scrolling(False)
        self.scroll.connect("scroll-event", self.scroll_history)
        self.stack.pack_start(self.scroll, True, True, 0)
        self.alert_slot = Gtk.Frame()
        self.alert_slot.set_shadow_type(Gtk.ShadowType.NONE)
        self.stack.pack_start(self.alert_slot, False, False, 0)
        self.window.connect("size-allocate", self.update_input_region)
        self.scroll.get_vadjustment().connect("value-changed", self.update_input_region)
        self.summary.show()
        self.stack.show()
        self.mode = "idle"
        self.rows = []
        self.status_labels = []
        self.status_timer = None
        self.alert_action = False

    def show_summary(self):
        for child in self.summary.get_children():
            child.destroy()
        status = card()
        status.get_style_context().add_class("status-card")
        readouts = Gtk.Box(orientation=Gtk.Orientation.HORIZONTAL, spacing=4)
        self.status_labels = []
        for index, value in enumerate(system_status()):
            label = text_label(value)
            if index:
                divider = Gtk.Separator(orientation=Gtk.Orientation.VERTICAL)
                divider.set_halign(Gtk.Align.CENTER)
                readouts.pack_start(divider, True, True, 0)
            readouts.pack_start(label, False, False, 0)
            self.status_labels.append(label)
        status.pack_start(readouts, False, False, 0)
        self.summary.pack_start(status, False, False, 0)

        rows = open_workspaces(read_json("swaymsg", "-r", "-t", "get_tree") or {})
        if rows:
            workspace_card = card()
            columns = 3
            grid = Gtk.Grid(column_homogeneous=True, column_spacing=10, row_spacing=4)
            name_widths = [
                Gtk.SizeGroup(mode=Gtk.SizeGroupMode.HORIZONTAL) for _ in range(columns)
            ]
            count_widths = [
                Gtk.SizeGroup(mode=Gtk.SizeGroupMode.HORIZONTAL) for _ in range(columns)
            ]
            for index, (name, count) in enumerate(rows):
                row, column = divmod(index, columns)
                cell = Gtk.Box(orientation=Gtk.Orientation.HORIZONTAL, spacing=5)
                label = text_label(" ".join(name.split()), bold=True, lines=1)
                label.set_line_wrap(False)
                label.set_width_chars(1)
                label.set_max_width_chars(5)
                count_label = Gtk.Label(label=str(count), xalign=1)
                name_widths[column].add_widget(label)
                count_widths[column].add_widget(count_label)
                cell.pack_start(label, False, False, 0)
                cell.pack_start(count_label, False, False, 0)
                grid.attach(cell, column, row, 1, 1)
            # Keep the same column widths when only one or two workspaces are occupied.
            for column in range(len(rows), columns):
                grid.attach(Gtk.Box(), column, 0, 1, 1)
            workspace_card.pack_start(grid, False, False, 0)
            self.summary.pack_start(workspace_card, False, False, 0)
        self.summary.show_all()

    def refresh_status(self):
        if self.mode == "idle":
            self.status_timer = None
            return False
        for label, value in zip(self.status_labels, system_status()):
            label.set_text(value)
        return True

    def notification_card(self, record, action, *, popup=False):
        box = card()
        if record["critical"]:
            box.get_style_context().add_class("critical-card")
        title = record["summary"] or record["app"] or "Notification"
        box.pack_start(
            text_label(title, bold=True, lines=3 if popup else None), False, False, 0
        )
        if record["body"]:
            box.pack_start(
                text_label(record["body"], lines=5 if popup else None), False, False, 0
            )
        if not popup:
            stamp = dt.datetime.fromtimestamp(record["received"])
            when = (
                stamp.strftime("%-I:%M %p")
                if stamp.date() == dt.date.today()
                else stamp.strftime("%b %-d, %-I:%M %p")
            )
            meta = " · ".join(filter(None, (record["app"], when)))
            box.pack_start(text_label(meta), False, False, 0)
        if action is not None:
            button = Gtk.Button()
            button.add(text_label(action[1][:100], lines=2))
            button.set_halign(Gtk.Align.START)
            button.set_can_focus(False)
            button.connect(
                "clicked", lambda *_args: self.invoke(record["id"], action[0])
            )
            box.pack_start(button, False, False, 0)
        target = Gtk.EventBox(visible_window=False)
        target.add(box)
        target.add_events(
            Gdk.EventMask.BUTTON_PRESS_MASK
            | Gdk.EventMask.BUTTON_RELEASE_MASK
            | Gdk.EventMask.SCROLL_MASK
            | Gdk.EventMask.SMOOTH_SCROLL_MASK
        )
        target.connect("button-release-event", self.dismiss_on_click, record["id"])
        return target

    def dismiss_on_click(self, _widget, event, entry_id):
        if event.button != Gdk.BUTTON_PRIMARY:
            return False
        self.dismiss(entry_id)
        return True

    def scroll_history(self, _widget, event):
        if event.direction == Gdk.ScrollDirection.SMOOTH:
            step = event.delta_y
        elif event.direction == Gdk.ScrollDirection.UP:
            step = -1
        elif event.direction == Gdk.ScrollDirection.DOWN:
            step = 1
        else:
            return False
        adjustment = self.scroll.get_vadjustment()
        adjustment.set_value(adjustment.get_value() + 52 * step)
        return True

    def show_history(self, records, actions, *, keep_scroll=False):
        previous = self.scroll.get_vadjustment().get_value() if keep_scroll else 0
        contents = Gtk.Box(orientation=Gtk.Orientation.VERTICAL, spacing=GAP)
        self.rows = []
        for record in records:
            row = self.notification_card(record, actions.get(record["id"]))
            contents.pack_start(row, False, False, 0)
            self.rows.append(row)
        if not self.rows:
            empty = card()
            empty.pack_start(text_label("No notifications"), False, False, 0)
            contents.pack_start(empty, False, False, 0)
        replace_child(self.scroll, contents)
        self.scroll.show()
        self.clear.set_label(f"Clear {len(self.rows)}")
        self.clear.set_visible(bool(self.rows))
        self.fit()
        if previous:
            GLib.idle_add(self.scroll.get_vadjustment().set_value, previous)

    def show_alert(self, record, action):
        replace_child(
            self.alert_slot, self.notification_card(record, action, popup=True)
        )
        self.alert_action = action is not None
        self.alert_slot.show()
        self.fit()

    def hide_alert(self):
        self.alert_slot.hide()
        self.fit()

    def remove_alert_action(self):
        if self.alert_action:
            self.alert_slot.get_child().get_child().get_children()[-1].destroy()
            self.alert_action = False
            self.fit()

    def set_mode(self, mode):
        if (self.mode == "history") != (mode == "history"):
            self.set_full_height(mode == "history")
        self.mode = mode
        self.summary.set_visible(mode != "idle")
        self.scroll.set_visible(mode == "history")
        if mode != "history":
            self.clear.hide()
        if mode != "idle" and self.status_timer is None:
            self.status_timer = GLib.timeout_add(STATUS_MS, self.refresh_status)
        self.fit()

    def fit(self):
        if self.mode != "idle" or self.alert_slot.get_visible():
            self.window.show()
            if self.mode != "history":
                self.window.resize(WIDTH, 1)
            GLib.idle_add(self.update_input_region)
        else:
            self.window.hide()

    def update_input_region(self, *_args):
        surface = self.window.get_window()
        if surface is None:
            return False
        region = cairo.Region()
        # The list is empty until history is first filled.
        if self.mode == "history" and self.scroll.get_child() is not None:
            origin = self.scroll.translate_coordinates(self.window, 0, 0)
            if origin is not None:
                clip_top = origin[1]
                clip_bottom = clip_top + self.scroll.get_allocated_height()
                viewport = self.scroll.get_child()
                # GTK's viewport moves its bin window when scrolled.
                offset = int(self.scroll.get_vadjustment().get_value())
                contents = viewport.get_child()
                for row in self.rows:
                    local = row.translate_coordinates(contents, 0, 0)
                    if local is None:
                        continue
                    y = clip_top + local[1] - offset
                    top = max(y, clip_top)
                    bottom = min(y + row.get_allocated_height(), clip_bottom)
                    if bottom > top:
                        region.union(
                            cairo.RectangleInt(
                                origin[0], top, row.get_allocated_width(), bottom - top
                            )
                        )
        for widget in (self.clear, self.alert_slot):
            if not widget.get_visible():
                continue
            origin = widget.translate_coordinates(self.window, 0, 0)
            if origin is not None:
                region.union(
                    cairo.RectangleInt(
                        *origin,
                        widget.get_allocated_width(),
                        widget.get_allocated_height(),
                    )
                )
        surface.input_shape_combine_region(region, 0, 0)
        return False


def sway_events(callback, disconnected):
    header = struct.Struct("=6sII")
    events = json.dumps(["bar_state_update", "binding", "shutdown"]).encode()
    try:
        with socket.socket(socket.AF_UNIX) as connection:
            connection.connect(os.environ["SWAYSOCK"])
            connection.sendall(header.pack(b"i3-ipc", len(events), 2) + events)
            with connection.makefile("rb") as stream:
                while data := stream.read(header.size):
                    magic, size, kind = header.unpack(data)
                    if magic != b"i3-ipc":
                        raise ValueError("Unexpected Sway IPC header")
                    event = json.loads(stream.read(size))
                    if kind == 2:
                        if not event.get("success"):
                            raise RuntimeError(
                                "Sway rejected the overlay event subscription"
                            )
                    else:
                        GLib.idle_add(callback, kind, event)
                        if kind == 0x80000006:
                            return
    except (OSError, KeyError, ValueError, struct.error, RuntimeError):
        LOGGER.exception("Sway event connection failed")
    GLib.idle_add(disconnected)


class PeekService:
    def __init__(self):
        state = Path(
            os.environ.get("STATE_DIRECTORY") or Path.home() / ".local/state/sway-peek"
        )
        state.mkdir(mode=0o700, parents=True, exist_ok=True)
        self.database = sqlite3.connect(state / "notifications.sqlite3")
        self.database.row_factory = sqlite3.Row
        self.database.execute("""
          CREATE TABLE IF NOT EXISTS notifications (
            id INTEGER PRIMARY KEY, received REAL NOT NULL, app TEXT NOT NULL,
            summary TEXT NOT NULL, body TEXT NOT NULL, critical INTEGER NOT NULL DEFAULT 0
          )
        """)
        columns = {
            column["name"]
            for column in self.database.execute("PRAGMA table_info(notifications)")
        }
        if "critical" not in columns:
            with self.database:
                self.database.execute(
                    "ALTER TABLE notifications ADD COLUMN critical INTEGER NOT NULL DEFAULT 0"
                )
        self.next_id = self.database.execute(
            "SELECT COALESCE(MAX(id), 0) + 1 FROM notifications"
        ).fetchone()[0]
        self.active = {}
        self.overlay = Overlay(self.invoke, self.dismiss, self.clear_all)
        self.hold_timer = None
        self.peek_timer = None
        self.alert_timer = None
        self.alert_id = None
        self.super_down = False
        self.solo_release = False
        self.history_already_open = False
        self.opened_on_hold = False
        self.other_binding = False
        self.exit_code = 0

        self.connection = Gio.bus_get_sync(Gio.BusType.SESSION, None)
        node = Gio.DBusNodeInfo.new_for_xml(INTERFACE)
        self.registration = self.connection.register_object(
            OBJECT, node.interfaces[0], self.method, None, None
        )
        result = self.connection.call_sync(
            "org.freedesktop.DBus",
            "/org/freedesktop/DBus",
            "org.freedesktop.DBus",
            "RequestName",
            GLib.Variant("(su)", (BUS, 4)),
            GLib.VariantType.new("(u)"),
            Gio.DBusCallFlags.NONE,
            1500,
            None,
        ).unpack()[0]
        if result != 1:
            raise RuntimeError("Another process owns the desktop notification service")
        self.connection.signal_subscribe(
            "org.freedesktop.DBus",
            "org.freedesktop.DBus",
            "NameOwnerChanged",
            "/org/freedesktop/DBus",
            None,
            Gio.DBusSignalFlags.NONE,
            self.publisher_changed,
        )
        threading.Thread(
            target=sway_events,
            args=(self.sway_event, self.sway_disconnected),
            daemon=True,
        ).start()
        LOGGER.info("Overlay and desktop notification service ready")

    def publisher_changed(
        self, _connection, _sender, _path, _interface, _signal, params
    ):
        name, _previous, present = params.unpack()
        if not name.startswith(":") or present:
            return
        changed = False
        for entry in self.active.values():
            if entry["sender"] == name and entry["action"] is not None:
                entry["action"] = None
                changed = True
        if changed and self.overlay.mode == "history":
            self.refresh_history(keep_scroll=True)
        if self.alert_id in self.active and not self.active[self.alert_id]["action"]:
            self.overlay.remove_alert_action()

    def method(
        self, _connection, sender, _path, _interface, method, params, invocation
    ):
        try:
            if method == "GetCapabilities":
                value = GLib.Variant("(as)", (["actions", "body", "persistence"],))
            elif method == "GetServerInformation":
                value = GLib.Variant("(ssss)", ("Sway Peek", "Local", "1.0", "1.2"))
            elif method == "Notify":
                value = GLib.Variant("(u)", (self.notify(sender, *params.unpack()),))
            elif method == "CloseNotification":
                entry_id = params.unpack()[0]
                if self.active.get(entry_id, {}).get("sender") == sender:
                    self.close(entry_id, 3)
                value = None
            else:
                invocation.return_dbus_error(
                    "org.freedesktop.DBus.Error.UnknownMethod", method
                )
                return
            invocation.return_value(value)
        except Exception:
            LOGGER.exception("Notification call failed")
            invocation.return_dbus_error(
                "org.freedesktop.DBus.Error.Failed", "Notification call failed"
            )

    def notify(
        self, sender, app, replaces, _icon, summary, body, actions, hints, expiry
    ):
        previous = self.active.get(replaces)
        if previous is not None and previous["sender"] == sender:
            entry_id = replaces
            remove_timer(previous["expiry"])
        else:
            entry_id = self.next_id
            self.next_id += 1
        record = {
            "id": entry_id,
            "received": time.time(),
            "app": app[:200],
            "summary": summary[:500],
            "body": body[:8000],
            "critical": hints.get("urgency", 1) == 2,
        }
        pairs = [
            (key, label.strip()) for key, label in zip(actions[::2], actions[1::2])
        ]
        action = next(
            (
                (key, label)
                for key, label in pairs
                if key and key != "default" and label
            ),
            None,
        )
        if action is None:
            action = next(
                ((key, label or "Open") for key, label in pairs if key == "default"),
                None,
            )
        timeout = (
            GLib.timeout_add(expiry, self.expire, entry_id) if expiry > 0 else None
        )
        self.active[entry_id] = {"sender": sender, "action": action, "expiry": timeout}
        with self.database:
            if hints.get("transient"):
                self.database.execute(
                    "DELETE FROM notifications WHERE id = ?", (entry_id,)
                )
            else:
                self.database.execute(
                    """INSERT OR REPLACE INTO notifications (id, received, app, summary, body, critical)
                       VALUES (:id, :received, :app, :summary, :body, :critical)""",
                    record,
                )
                self.database.execute(
                    """
                  DELETE FROM notifications WHERE id IN (
                    SELECT id FROM notifications ORDER BY received DESC, id DESC LIMIT -1 OFFSET ?
                  )
                """,
                    (HISTORY_LIMIT,),
                )
        while len(self.active) > HISTORY_LIMIT:
            self.close(next(iter(self.active)), 1)

        if self.overlay.mode == "history":
            self.refresh_history(keep_scroll=True)
        elif record["critical"]:
            remove_timer(self.alert_timer)
            self.alert_id = entry_id
            self.overlay.show_alert(record, action)
            self.alert_timer = GLib.timeout_add(ALERT_MS, self.timeout_alert)
        elif self.alert_id == entry_id:
            self.clear_alert()
        return entry_id

    def expire(self, entry_id):
        self.active[entry_id]["expiry"] = None
        self.close(entry_id, 1)
        return False

    def close(self, entry_id, reason, *, forget=False):
        entry = self.active.pop(entry_id, None)
        if forget:
            with self.database:
                self.database.execute(
                    "DELETE FROM notifications WHERE id = ?", (entry_id,)
                )
        if self.alert_id == entry_id:
            self.clear_alert()
        if entry is not None:
            remove_timer(entry["expiry"])
            self.connection.emit_signal(
                entry["sender"],
                OBJECT,
                BUS,
                "NotificationClosed",
                GLib.Variant("(uu)", (entry_id, reason)),
            )
        if self.overlay.mode == "history" and (forget or (entry and entry["action"])):
            self.refresh_history(keep_scroll=True)

    def dismiss(self, entry_id):
        self.close(entry_id, 2, forget=True)

    def clear_all(self):
        with self.database:
            self.database.execute("DELETE FROM notifications")
        for entry_id in list(self.active):
            self.close(entry_id, 2)
        self.refresh_history()

    def invoke(self, entry_id, action):
        entry = self.active.get(entry_id)
        if entry is None:
            return
        self.connection.emit_signal(
            entry["sender"],
            OBJECT,
            BUS,
            "ActionInvoked",
            GLib.Variant("(us)", (entry_id, action)),
        )
        self.dismiss(entry_id)

    def clear_alert(self):
        remove_timer(self.alert_timer)
        self.timeout_alert()

    def timeout_alert(self):
        self.alert_id = None
        self.alert_timer = None
        self.overlay.hide_alert()
        return False

    def refresh_history(self, *, keep_scroll=False):
        records = self.database.execute(
            "SELECT * FROM notifications ORDER BY received DESC, id DESC"
        ).fetchall()
        actions = {
            entry_id: details["action"] for entry_id, details in self.active.items()
        }
        self.overlay.show_history(records, actions, keep_scroll=keep_scroll)

    def sway_event(self, kind, event):
        if kind == 0x80000014 and event.get("id") == BAR_ID:
            remove_timer(self.hold_timer)
            self.hold_timer = None
            self.super_down = bool(event.get("visible_by_modifier"))
            if self.super_down:
                self.solo_release = False
                self.history_already_open = self.overlay.mode == "history"
                self.opened_on_hold = False
                self.other_binding = False
                self.hold_timer = GLib.timeout_add(HOLD_MS, self.hold)
            elif not self.solo_release:
                self.cancel_hold_view()
        elif kind == 0x80000005:
            if event.get("binding", {}).get("command") == TAP_BINDING:
                self.solo_release = True
                if not self.opened_on_hold and not self.other_binding:
                    self.tap()
            elif self.super_down:
                remove_timer(self.hold_timer)
                self.hold_timer = None
                self.other_binding = True
                self.cancel_hold_view()
        elif kind == 0x80000006:
            Gtk.main_quit()

    def cancel_hold_view(self):
        if self.opened_on_hold and not self.history_already_open:
            self.overlay.set_mode("idle")

    def sway_disconnected(self):
        self.exit_code = 1
        Gtk.main_quit()

    def tap(self):
        remove_timer(self.peek_timer)
        self.peek_timer = None
        if self.overlay.mode == "history":
            self.overlay.set_mode("idle")
        else:
            self.overlay.show_summary()
            self.overlay.set_mode("peek")
            self.peek_timer = GLib.timeout_add(PEEK_MS, self.timeout_peek)

    def timeout_peek(self):
        self.peek_timer = None
        self.overlay.set_mode("idle")
        return False

    def hold(self):
        self.hold_timer = None
        self.opened_on_hold = True
        remove_timer(self.peek_timer)
        self.peek_timer = None
        self.clear_alert()
        self.overlay.show_summary()
        self.overlay.set_mode("history")
        self.refresh_history()
        return False


def main():
    logging.basicConfig(level=logging.INFO, format="%(levelname)s: %(message)s")
    Gdk.set_allowed_backends("wayland")
    available, _ = Gtk.init_check()
    if not available:
        raise RuntimeError("Could not open the Sway Wayland display")
    service = PeekService()
    GLib.unix_signal_add(GLib.PRIORITY_DEFAULT, signal.SIGTERM, Gtk.main_quit)
    Gtk.main()
    return service.exit_code


if __name__ == "__main__":
    raise SystemExit(main())
