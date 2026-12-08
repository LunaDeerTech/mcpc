"""A fullscreen Wayland test window that reports the input its widgets receive."""
import gi

gi.require_version("Gtk", "3.0")
gi.require_version("Gdk", "3.0")
from gi.repository import Gdk, Gtk

window = Gtk.Window(title="MCPC desktop test")
window.fullscreen()
pad = Gtk.EventBox()
entry = Gtk.Entry()
layout = Gtk.Box(orientation=Gtk.Orientation.VERTICAL)
layout.pack_start(pad, True, True, 0)
layout.pack_start(entry, False, True, 0)
window.add(layout)


colors = Gtk.CssProvider()
colors.load_from_data(b"* { background-color: #d21219; } .clicked { background-color: #21ac53; }")
pad.get_style_context().add_provider(colors, Gtk.STYLE_PROVIDER_PRIORITY_APPLICATION)


def pointer(widget, event, kind):
    # Convert the surface position to the containing screenshot pixel.
    x, y = int(event.x_root), int(event.y_root)
    if kind == "down":
        widget.get_style_context().add_class("clicked")
        entry.grab_focus()
    print(f"{kind} {x} {y}", flush=True)


mask = Gdk.EventMask
pad.add_events(mask.POINTER_MOTION_MASK | mask.BUTTON_PRESS_MASK
               | mask.BUTTON_RELEASE_MASK | mask.SCROLL_MASK | mask.SMOOTH_SCROLL_MASK)
for signal, kind in (("motion-notify-event", "move"), ("button-press-event", "down"),
                     ("button-release-event", "up"), ("scroll-event", "scroll")):
    pad.connect(signal, pointer, kind)
entry.connect("changed", lambda widget: print("text", widget.get_text(), flush=True))
window.show_all()
entry.grab_focus()


def ready(clock):
    clock.disconnect_by_func(ready)
    print("ready", flush=True)


window.get_frame_clock().connect("after-paint", ready)
window.connect("destroy", Gtk.main_quit)
Gtk.main()
