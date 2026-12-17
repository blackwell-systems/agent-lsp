open Person
open Greeter

[<EntryPoint>]
let main _ =
    let alice = { Name = "Alice"; Age = 30 }
    printfn "%s" (greet alice)
    greetAll [ alice ] |> List.iter (printfn "%s")
    0
