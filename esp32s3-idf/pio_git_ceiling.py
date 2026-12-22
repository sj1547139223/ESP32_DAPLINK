import os

Import("env")

idf_dir = env.PioPlatform().get_package_dir("framework-espidf")
if idf_dir:
    parent = os.path.dirname(os.path.normpath(idf_dir))
    sep = ";" if os.name == "nt" else ":"
    cur = os.environ.get("GIT_CEILING_DIRECTORIES", "")
    parts = [p for p in cur.split(sep) if p] if cur else []
    if parent not in parts:
        parts.append(parent)
        val = sep.join(parts)
        os.environ["GIT_CEILING_DIRECTORIES"] = val
        env["ENV"]["GIT_CEILING_DIRECTORIES"] = val
