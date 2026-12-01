# Example output: kettle and scale stand

The final revision (rev C) of the part shown at the top of the main
README, exactly as paper-loop filed it:

| File | What it is |
|---|---|
| `kettle_scale_stand_rev_C.step` | the CAD model |
| `kettle_scale_stand_rev_C.stl` | the mesh for a slicer |
| `kettle_scale_stand_rev_C.py` | the build123d script Claude wrote. Dimensions it read off the sketch are marked `READ`; the ones it chose are marked `ASSUMED`. |

To run the script yourself:

```sh
OUT_DIR=. uv run --with build123d==0.13.0 python kettle_scale_stand_rev_C.py
```
