# dmgbuild settings that produced dmg/DS_Store, the DMG window layout
# make-dmg.sh stages into every DMG. Regenerate (after changing the window,
# icon positions or the background) with:
#
#   swift dmg/render-background.swift /tmp/bg
#   tiffutil -cathidpicheck /tmp/bg/background.png /tmp/bg/background@2x.png -out dmg/background.tiff
#   uvx --from dmgbuild dmgbuild -s dmg/layout-settings.py \
#       -D app="/Applications/MCP Hub.app" -D background=$PWD/dmg/background.tiff "MCP Hub" /tmp/layout.dmg
#   hdiutil attach /tmp/layout.dmg && cp "/Volumes/MCP Hub/.DS_Store" dmg/DS_Store && hdiutil detach "/Volumes/MCP Hub"
#
# The volume name must stay "MCP Hub" and the background ".background.tiff"
# at the volume root: the layout refers to the background by that path.
import os
app = defines.get("app")
format = "UDZO"
filesystem = "HFS+"
files = [app]
symlinks = {"Applications": "/Applications"}
hide_extension = [os.path.basename(app)]
# The background file is hidden, but Finder still draws it for anyone who
# shows hidden files; park it well outside the window.
icon_locations = {os.path.basename(app): (160, 190), "Applications": (440, 190), ".background.tiff": (900, 900)}
background = defines.get("background")
# 500 tall, not the background's 480: the window rect includes the title
# bar, and Finder may add tab, path and status bars on top.
window_rect = ((200, 120), (600, 500))
default_view = "icon-view"
show_status_bar = False
show_tab_view = False
show_toolbar = False
show_pathbar = False
show_sidebar = False
icon_size = 110
text_size = 13
